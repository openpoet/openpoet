// ==================== FRONTEND LOGGER (flog) ====================
// Lightweight logging utility that prints to console AND transmits to backend.
// Usage: flog('TAG', 'message', { optional: 'data' })
// Batches logs and flushes every 500ms to avoid flooding.
var flog = (() => {
    const queue = [];
    let timer = null;
    const FLUSH_INTERVAL = 500;
    const MAX_QUEUE = 50;

    function flush() {
        if (queue.length === 0) return;
        const batch = queue.splice(0, MAX_QUEUE);
        const payload = { logs: batch };
        try {
            navigator.sendBeacon?.('/api/client-log', new Blob([JSON.stringify(payload)], { type: 'application/json' }))
                || fetch('/api/client-log', { method: 'POST', body: JSON.stringify(payload), headers: { 'Content-Type': 'application/json' }, keepalive: true }).catch(() => {});
        } catch (e) { /* swallow */ }
    }

    function schedule() {
        if (!timer) {
            timer = setTimeout(() => { timer = null; flush(); }, FLUSH_INTERVAL);
        }
    }

    return function flog(tag, msg, data) {
        const ts = new Date().toISOString().slice(11, 23); // HH:mm:ss.SSS
        const fullMsg = data !== undefined ? `${msg} ${JSON.stringify(data)}` : msg;
        console.log(`[${tag}] ${fullMsg}`);
        queue.push({ tag, msg: fullMsg, ts });
        if (queue.length >= MAX_QUEUE) flush();
        else schedule();
    };
})();
window.flog = flog;

// OpenPoet Application
class OpenPoet {
    constructor() {
        this.ws = null;
        this.currentView = 'projects';
        this.currentSession = null;
        this.projects = [];
        this.sessions = [];
        this.skills = [];
        this.mcpServers = [];
        this.agents = [];

        // Tab management
        this.openTabs = new Map(); // sessionId -> { projectName, sessionName }
        this.tabGroups = new Map(); // projectId -> group element
        this.groupingEnabled = true; // Toggle for flat vs grouped view

        // Session creation tracking (prevent race conditions)
        this.pendingSessionOpen = null; // { sessionId, timestamp }
        this.recentlyCreatedSessions = new Set(); // Track sessions created in last 5 seconds
        this._loadSessionsPromise = null; // Re-entrancy guard for loadSessions()

        // View state preservation (scroll, filters, tabs)
        this._viewState = {};

        // URL state is the shareable source of truth for navigation. This guard
        // prevents browser back/forward restoration from creating new entries.
        this._restoringURLState = false;
        this._initialURLRestored = false;
        this._pendingLink = null; // { token, version }: the link being opened, or that failed to open
        this._linkSlowTimer = null;

        // All-tasks view mode: 'grouped' (default) or 'flat'
        this._allTasksViewMode = localStorage.getItem('openpoet-tasks-view-mode') || 'grouped';
        this._collapsedProjectGroups = new Set();

        // Update banner guard (initialized before init() to prevent race with SW message listener)
        this._updateBannerShown = false;

        this.init();
    }

    init() {
        this.setupNavigation();
        this._announceLinkInAddress();
        this._initTunnelEncryption();
        this.setupWebSocket();
        this.loadInitialData();
        this.setupEventListeners();
        this.setupKeyboardShortcuts();
        this.setupStatusListener();

        // Tick elapsed times on session cards every 30s
        setInterval(() => {
            document.querySelectorAll('.session-elapsed[data-start]').forEach(el => {
                el.textContent = this.formatElapsed(el.dataset.start);
            });
        }, 30000);

        // Listen for real-time execution mode changes from HookManager
        document.addEventListener('session-mode-changed', (e) => {
            const { sessionId, mode } = e.detail;
            const badge = document.querySelector(`[data-session-mode="${sessionId}"]`);
            if (badge) {
                const labels = { plan_mode: 'Plan', executing: 'Exec', idle: 'Idle' };
                badge.className = `badge badge-mode-${mode}`;
                badge.textContent = labels[mode] || mode;
            }
        });

        // Setup all tasks filters
        this.setupAllTasksFilters();

        // Create tooltip singleton for truncated session names
        this._tooltipEl = document.createElement('div');
        this._tooltipEl.className = 'session-name-tooltip';
        document.body.appendChild(this._tooltipEl);
        this._activePopup = null;

        // Setup mobile session dropdown
        this.setupMobileSessionDropdown();

        // Setup mobile terminal input
        this.setupMobileTerminalInput();

        // Load any pending AI suggestions
        setTimeout(() => this._loadPendingSuggestions(), 2000);

        // Listen for hash changes (from notification clicks via service worker)
        window.addEventListener('hashchange', () => this._handleHashNavigation());
        window.addEventListener('popstate', () => this._restoreURLState());

        // Listen for service worker messages
        if ('serviceWorker' in navigator) {
            navigator.serviceWorker.addEventListener('message', (event) => {
                if (event.data && event.data.type === 'navigate_to_link') {
                    window.notifBadge?._navigateToLink(event.data.link);
                } else if (event.data && event.data.type === 'navigate_to_session') {
                    this.openTerminal(event.data.session_id);
                } else if (event.data && event.data.type === 'sw_updated') {
                    // Defense-in-depth: skip if we just applied an update and are mid-reload
                    if (sessionStorage.getItem('openpoet-update-applying')) return;
                    const metaVersion = document.querySelector('meta[name="app-version"]')?.content;
                    if (metaVersion && event.data.version &&
                        event.data.version !== 'openpoet-' + metaVersion) {
                        this.showUpdateBanner();
                    }
                }
            });
        }

        // Setup auto-update version check
        this.setupVersionCheck();
    }

    // Navigation
    setupNavigation() {
        // Desktop sidebar navigation
        document.querySelectorAll('.nav-item').forEach(item => {
            item.addEventListener('click', (e) => {
                e.preventDefault();
                const view = item.dataset.view;
                if (view) this.showView(view);
            });
        });

        // Mobile navigation
        document.querySelectorAll('.mobile-nav-item').forEach(item => {
            item.addEventListener('click', (e) => {
                e.preventDefault();
                const view = item.dataset.view;
                if (view) this.showView(view);
            });
        });

        // Sidebar toggle
        document.getElementById('sidebar-toggle')?.addEventListener('click', () => {
            document.getElementById('sidebar').classList.toggle('open');
        });
    }

    showView(viewName, options = {}) {
        if (options.updateURL !== false) this._abandonPendingLink();

        // Capture state of current view before leaving
        if (this.currentView) {
            this._captureViewState(this.currentView);
        }

        // Hide all views
        document.querySelectorAll('.view').forEach(v => v.classList.remove('active'));

        // Show selected view
        const view = document.getElementById(`view-${viewName}`);
        if (view) view.classList.add('active');

        // Update navigation - project-detail keeps "Projects" active
        const navView = viewName === 'project-detail' ? 'projects' : viewName;
        document.querySelectorAll('.nav-item, .mobile-nav-item').forEach(item => {
            item.classList.toggle('active', item.dataset.view === navView);
        });

        this.currentView = viewName;
        if (viewName === 'terminal') {
            window.terminalManager?.resumeActiveResize?.();
        } else {
            window.terminalManager?.releaseAllResize?.();
        }

        // Close sidebar on mobile
        document.getElementById('sidebar')?.classList.remove('open');

        // Dismiss any active session name tooltip/popup
        this._hideSessionTooltip();
        this._hideSessionPopup();

        // Restore state of target view (filters/tabs BEFORE data refresh)
        this._restoreViewState(viewName);

        // Refresh view data
        this.refreshViewData(viewName);

        if (options.updateURL !== false) {
            this._syncURLState();
        }
    }

    async _goToMostRecentSession() {
        // Close sidebar on mobile
        document.getElementById('sidebar')?.classList.remove('open');

        try {
            // Fetch fresh session data
            this.sessions = await this.api('GET', '/sessions?view=summary');
            const activeSessions = this.sessions.filter(s => s.status === 'running' || s.status === 'starting');

            if (activeSessions.length === 0) {
                this._showSessionsEmptyState();
                return;
            }

            // Sort by start_time descending to get most recent
            activeSessions.sort((a, b) => new Date(b.start_time) - new Date(a.start_time));
            const mostRecent = activeSessions[0];

            // If already on terminal view with this session active, just ensure nav state
            if (this.currentView === 'terminal' && this.currentSession === mostRecent.id) {
                this._updateNavForTerminal();
                return;
            }

            // Open terminal directly
            await this.openTerminal(mostRecent.id);
            this._updateNavForTerminal();
        } catch (error) {
            this._showApiError(error);
        }
    }

    _showSessionsEmptyState(options = {}) {
        // Show the sessions view with empty state
        document.querySelectorAll('.view').forEach(v => v.classList.remove('active'));
        document.getElementById('view-sessions').classList.add('active');
        this.currentView = 'sessions-empty';

        // Highlight sessions nav
        document.querySelectorAll('.nav-item, .mobile-nav-item').forEach(item => {
            item.classList.toggle('active', item.dataset.view === 'sessions');
        });

        // Render empty state content
        const container = document.getElementById('sessions-list');
        if (container) {
            container.innerHTML = `
                <div class="empty-state">
                    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                        <polyline points="4 17 10 11 4 5"></polyline>
                        <line x1="12" y1="19" x2="20" y2="19"></line>
                    </svg>
                    <h3>No active sessions</h3>
                    <p>Click "New Session" to start one</p>
                </div>
            `;
        }

        if (options.updateURL !== false) {
            this._syncURLState();
        }
    }

    _updateNavForTerminal() {
        document.querySelectorAll('.nav-item, .mobile-nav-item').forEach(item => {
            item.classList.toggle('active', item.dataset.view === 'sessions');
        });
    }

    // Ensure the terminal view is visible (switch from any other view)
    showTerminalView(options = {}) {
        if (options.updateURL !== false) this._abandonPendingLink();
        if (!document.querySelector('.terminal-view.active')) {
            document.querySelectorAll('.view').forEach(v => v.classList.remove('active'));
            document.getElementById('view-terminal').classList.add('active');
            this.currentView = 'terminal';
        }
        this._updateNavForTerminal();
        window.terminalManager?.resumeActiveResize?.();
        if (options.updateURL !== false) {
            this._syncURLState();
        }
    }

    _normalizedURLView() {
        return this.currentView === 'sessions-empty' ? 'sessions' : (this.currentView || 'projects');
    }

    _documentURLToken(route) {
        if (!route) return '';
        if (route.kind === 'document' && route.id) return String(route.id);
        if (route.kind === 'artifact' && route.id) return `artifact:${route.id}`;
        if (route.kind === 'plan' && route.sessionId) return `plan:${route.sessionId}`;
        if (route.kind === 'task' && route.projectId && route.taskId) {
            return `task:${route.projectId}:${route.taskId}`;
        }
        return '';
    }

    _currentURLState() {
        const view = this._normalizedURLView();
        const state = { view };

        if (view === 'project-detail' && this._detailProject?.id) {
            state.project = String(this._detailProject.id);
        }

        if (view === 'decisions') {
            const ref = window.decisionQueue?.getURLState?.() || this._pendingDecisionRef;
            if (ref) state.decision = ref;
        }

        if (view === 'terminal' && this.currentSession) {
            state.session = String(this.currentSession);
            const session = this.sessions.find(s => s.id === this.currentSession);
            if (session?.project_id) state.project = String(session.project_id);
        }

        // An open artifact sits on top of whatever the document viewer shows.
        const docRoute = window.artifactViewer?.getURLState?.() || window.docViewer?.getURLState?.();
        const doc = this._documentURLToken(docRoute);
        if (doc) state.doc = doc;
        // An artifact opened on an older version keeps that version in the URL.
        if (doc && docRoute?.kind === 'artifact' && docRoute.version) state.docVersion = String(docRoute.version);
        // A link that is still opening, or failed to open, keeps its place.
        if (!doc && this._pendingLink) {
            state.doc = this._pendingLink.token;
            if (this._pendingLink.version) state.docVersion = this._pendingLink.version;
        }
        if (!state.project && docRoute?.projectId) state.project = String(docRoute.projectId);
        if (!state.project && docRoute?.kind === 'plan' && docRoute.sessionId) {
            const planSession = this.sessions.find(s => s.id === docRoute.sessionId);
            if (planSession?.project_id) state.project = String(planSession.project_id);
        }

        if (view === 'tasks') {
            state.taskStatus = document.getElementById('filter-status')?.value || '';
            state.taskPriority = document.getElementById('filter-priority')?.value || '';
            state.taskProject = document.getElementById('filter-project')?.value || '';
            state.taskSearch = document.getElementById('filter-search')?.value || '';
            state.taskMode = this._allTasksViewMode || 'grouped';
        }

        if (view === 'config') {
            state.configTab = document.querySelector('.tab-btn.active')?.dataset.tab || 'skills';
            state.skillSearch = this._skillSearch || '';
            state.skillCategory = this._skillFilterCategory || '';
            state.skillStatus = this._skillFilterStatus || '';
        }

        return state;
    }

    _urlForState(state) {
        const url = new URL(window.location.href);
        const ownedParams = [
            'view', 'project', 'session', 'doc', 'v',
            'task_status', 'task_priority', 'task_project', 'task_q', 'task_mode',
            'config_tab', 'skill_q', 'skill_category', 'skill_status', 'decision'
        ];
        ownedParams.forEach(name => url.searchParams.delete(name));

        url.searchParams.set('view', state.view || 'projects');
        if (state.project) url.searchParams.set('project', state.project);
        if (state.session) url.searchParams.set('session', state.session);
        if (state.doc) url.searchParams.set('doc', state.doc);
        if (state.doc && state.docVersion) url.searchParams.set('v', state.docVersion);
        if (state.view === 'decisions' && state.decision) url.searchParams.set('decision', state.decision);

        if (state.view === 'tasks') {
            if (state.taskStatus) url.searchParams.set('task_status', state.taskStatus);
            if (state.taskPriority) url.searchParams.set('task_priority', state.taskPriority);
            if (state.taskProject) url.searchParams.set('task_project', state.taskProject);
            if (state.taskSearch) url.searchParams.set('task_q', state.taskSearch);
            if (state.taskMode && state.taskMode !== 'grouped') url.searchParams.set('task_mode', state.taskMode);
        }

        if (state.view === 'config') {
            if (state.configTab && state.configTab !== 'skills') url.searchParams.set('config_tab', state.configTab);
            if (state.skillSearch) url.searchParams.set('skill_q', state.skillSearch);
            if (state.skillCategory) url.searchParams.set('skill_category', state.skillCategory);
            if (state.skillStatus) url.searchParams.set('skill_status', state.skillStatus);
        }

        url.hash = '';
        return `${url.pathname}${url.search}`;
    }

    // How long a link may take to open before a retry is offered.
    static LINK_SLOW_MS = 15000;

    // Links handed out by the server are paths (see docs/links.md). The app
    // keeps its state in the query string, so a path link is translated into
    // that form as soon as the page loads. Returns the query parameters the
    // path stands for, or null when it is not a link path.
    static routeFromAppPath(pathname, search = '') {
        const match = String(pathname || '').match(/^\/app\/(artifact|doc|session|project|task|decision)\/([^/]+)(?:\/([^/]+))?\/?$/);
        if (!match) return null;
        let first, second;
        try {
            first = decodeURIComponent(match[2]);
            second = match[3] ? decodeURIComponent(match[3]) : '';
        } catch {
            return null;
        }
        const kind = match[1];
        if (kind === 'task') {
            return /^\d+$/.test(first) && /^\d+$/.test(second) ? { view: 'tasks', doc: `task:${first}:${second}` } : null;
        }
        if (second) return null;
        if (kind === 'artifact') {
            if (!/^[a-zA-Z0-9-]+$/.test(first)) return null;
            const route = { doc: `artifact:${first}` };
            const version = new URLSearchParams(search).get('v') || '';
            if (/^[1-9]\d*$/.test(version)) route.v = version;
            return route;
        }
        if (kind === 'doc') return /^[a-zA-Z0-9:_-]+$/.test(first) ? { doc: first } : null;
        if (kind === 'session') return /^[a-zA-Z0-9:_-]+$/.test(first) ? { view: 'terminal', session: first } : null;
        if (kind === 'project') return /^\d+$/.test(first) ? { view: 'project-detail', project: first } : null;
        if (kind === 'decision') return /^[a-zA-Z0-9_-]+$/.test(first) ? { view: 'decisions', decision: first } : null;
        return null;
    }

    // Rewrites a /app/... link path into the canonical query-string URL, in
    // place. Returns true when the address was a link path.
    _adoptAppPathRoute() {
        if (!/^\/app(\/|$)/.test(window.location.pathname)) return false;
        const route = OpenPoet.routeFromAppPath(window.location.pathname, window.location.search);
        const query = route ? new URLSearchParams(route).toString() : '';
        window.history.replaceState(null, '', `/${query ? '?' + query : ''}${window.location.hash}`);
        return true;
    }

    _syncURLState(options = {}) {
        if (this._restoringURLState || !this._initialURLRestored) return;
        const nextURL = this._urlForState(this._currentURLState());
        const currentURL = `${window.location.pathname}${window.location.search}`;
        if (nextURL === currentURL && !window.location.hash) return;
        const method = options.replace ? 'replaceState' : 'pushState';
        window.history[method]({ openpoet: true }, '', nextURL);
    }

    _readURLState() {
        const params = new URLSearchParams(window.location.search);
        const allowedViews = new Set(['projects', 'project-detail', 'sessions', 'tasks', 'terminal', 'config', 'decisions']);
        const doc = params.get('doc') || '';
        let view = params.get('view') || '';
        if (!view && params.get('session')) view = 'terminal';
        if (!view && params.get('project')) view = 'project-detail';
        if (!view && doc.startsWith('task:')) view = 'tasks';
        if (!allowedViews.has(view)) view = 'projects';

        return {
            view,
            project: params.get('project') || '',
            decision: params.get('decision') || '',
            session: params.get('session') || '',
            doc,
            docVersion: /^[1-9]\d*$/.test(params.get('v') || '') ? params.get('v') : '',
            taskStatus: params.get('task_status') || '',
            taskPriority: params.get('task_priority') || '',
            taskProject: params.get('task_project') || '',
            taskSearch: params.get('task_q') || '',
            taskMode: params.get('task_mode') === 'flat' ? 'flat' : 'grouped',
            configTab: params.get('config_tab') || 'skills',
            skillSearch: params.get('skill_q') || '',
            skillCategory: params.get('skill_category') || '',
            skillStatus: params.get('skill_status') || ''
        };
    }

    _hasExplicitURLState() {
        const params = new URLSearchParams(window.location.search);
        return [
            'view', 'project', 'session', 'doc',
            'task_status', 'task_priority', 'task_project', 'task_q', 'task_mode',
            'config_tab', 'skill_q', 'skill_category', 'skill_status'
        ].some(name => params.has(name));
    }

    _applyTaskURLState(state) {
        const statusEl = document.getElementById('filter-status');
        const priorityEl = document.getElementById('filter-priority');
        const projectEl = document.getElementById('filter-project');
        const searchEl = document.getElementById('filter-search');
        if (statusEl) statusEl.value = state.taskStatus;
        if (priorityEl) priorityEl.value = state.taskPriority;
        if (projectEl) projectEl.value = state.taskProject;
        if (searchEl) searchEl.value = state.taskSearch;
        this._pendingFilterProject = state.taskProject;
        this._allTasksViewMode = state.taskMode;
        this._viewState.tasks = {
            ...(this._viewState.tasks || {}),
            filterStatus: state.taskStatus,
            filterPriority: state.taskPriority,
            filterProject: state.taskProject,
            filterSearch: state.taskSearch,
            viewMode: state.taskMode
        };
        document.querySelectorAll('#view-mode-toggle .view-mode-btn').forEach(btn => {
            btn.classList.toggle('active', btn.dataset.mode === state.taskMode);
        });
    }

    _applyConfigURLState(state) {
        const validTabs = new Set(['skills', 'mcps', 'ai-providers', 'agents', 'settings', 'tokens']);
        const activeTab = validTabs.has(state.configTab) ? state.configTab : 'skills';
        document.querySelectorAll('.tab-btn').forEach(btn => {
            btn.classList.toggle('active', btn.dataset.tab === activeTab);
        });
        this._skillSearch = state.skillSearch;
        this._skillFilterCategory = state.skillCategory;
        this._skillFilterStatus = state.skillStatus;
        this._viewState.config = {
            ...(this._viewState.config || {}),
            activeTab,
            skillSearch: state.skillSearch,
            skillFilterCategory: state.skillCategory,
            skillFilterStatus: state.skillStatus
        };
    }

    // The viewers live in scripts that load after this one, and on a slow
    // connection that takes many seconds. Waits for as long as the page is
    // still loading them, and throws when it finished without them (a script
    // failed to load).
    async _waitForViewers(token) {
        const once = (target, type) => new Promise(resolve => target.addEventListener(type, () => setTimeout(resolve, 0), { once: true }));
        if (this._viewersReady(token)) return;
        if (document.readyState === 'loading') await once(document, 'DOMContentLoaded');
        if (this._viewersReady(token)) return;
        if (document.readyState !== 'complete') await once(window, 'load');
        if (this._viewersReady(token)) return;
        const error = new Error('The viewer scripts did not load');
        error.viewerMissing = true;
        throw error;
    }

    // Whether the viewers a document token may need exist. A task and a plan
    // open in the document viewer; a document may turn out to be an artifact.
    _viewersReady(token) {
        if (token.startsWith('artifact:')) return !!window.artifactViewer;
        if (/^(task|plan):/.test(token)) return !!window.docViewer;
        return !!window.docViewer && !!window.artifactViewer;
    }

    // Opens the item the address names. Until it is open, the item is this
    // app's pending link: it stays in the address (see _currentURLState), so a
    // failure can be tried again, here or by reloading the page.
    async _restoreDocumentFromURL(token, version = '') {
        if (!token) return;
        const link = { token, version: String(version || '') };
        this._pendingLink = link;
        this._showLinkStatus('opening');
        try {
            await this._waitForViewers(token);
            if (this._pendingLink !== link) return; // the user went elsewhere meanwhile
            await this._openDocumentToken(token, link.version);
            if (this._pendingLink === link) this._clearPendingLink();
        } catch (error) {
            if (this._pendingLink !== link) return;
            console.error('Failed to open the link', token, error);
            window.artifactViewer?.dismiss?.({ updateURL: false });
            this._viewingTaskDetail = null;
            this._showLinkStatus('failed', error);
        }
    }

    async _openDocumentToken(token, version) {
        const opts = { recordHistory: false, throwOnError: true };
        if (token.startsWith('artifact:')) {
            if (version) opts.version = Number(version);
            await window.artifactViewer.open(token.slice('artifact:'.length), opts);
            return;
        }

        const taskMatch = token.match(/^task:(\d+):(\d+)$/);
        if (taskMatch) {
            await this.viewTaskDetail(Number(taskMatch[1]), Number(taskMatch[2]), opts);
            return;
        }

        if (token.startsWith('plan:')) {
            await this.openTaskDoc(token, 'plan', opts);
            return;
        }

        await window.docViewer.open(token, opts);
    }

    _clearPendingLink() {
        this._pendingLink = null;
        this._hideLinkStatus();
    }

    // The user moved on before the link opened: it must neither open over what
    // they are doing now nor hold the address any longer.
    _abandonPendingLink() {
        if (!this._pendingLink) return;
        this._clearPendingLink();
        this._restoringURLState = false;
        this._initialURLRestored = true;
    }

    _retryPendingLink() {
        const link = this._pendingLink;
        // Without the viewer scripts only loading the page again can help. The
        // address still holds the link.
        if (!link || !this._viewersReady(link.token)) {
            window.location.reload();
            return;
        }
        this._hideLinkStatus(); // the wait starts over
        this._restoreURLState();
    }

    _dismissPendingLink() {
        this._abandonPendingLink();
        this._hideLinkStatus();
        this._syncURLState({ replace: true });
    }

    // Says what is happening to a link being opened: 'opening' (which offers a
    // retry once it takes long) or 'failed'.
    _showLinkStatus(state, error = null) {
        const el = document.getElementById('link-status');
        if (!el) return;
        // Opening goes through several steps: they count as one wait.
        if (state === 'opening' && el.dataset.state === state && !el.classList.contains('hidden')) return;
        clearTimeout(this._linkSlowTimer);
        let message = 'Abrindo…';
        if (state === 'failed') {
            if (error?.status === 404) {
                message = 'Este item não existe neste OpenPoet. O link pode ser de outra instância, ou o item foi removido.';
            } else if (error?.viewerMissing) {
                message = 'Não foi possível abrir o link: parte da página não carregou.';
            } else {
                message = 'Não foi possível abrir o link. Confira a conexão.';
            }
        } else {
            this._linkSlowTimer = setTimeout(() => {
                document.getElementById('link-status-text').textContent = 'Abrindo… A conexão está lenta.';
                document.getElementById('link-status-retry').classList.remove('hidden');
            }, OpenPoet.LINK_SLOW_MS);
        }
        document.getElementById('link-status-text').textContent = message;
        document.getElementById('link-status-retry').classList.toggle('hidden', state !== 'failed');
        document.getElementById('link-status-close').classList.toggle('hidden', state !== 'failed');
        el.dataset.state = state;
        el.classList.remove('hidden');
    }

    _hideLinkStatus() {
        clearTimeout(this._linkSlowTimer);
        document.getElementById('link-status')?.classList.add('hidden');
    }

    // The projects and sessions load before a link is opened: show from the
    // start that the link was understood.
    _announceLinkInAddress() {
        document.getElementById('link-status-retry')?.addEventListener('click', () => this._retryPendingLink());
        document.getElementById('link-status-close')?.addEventListener('click', () => this._dismissPendingLink());
        const route = OpenPoet.routeFromAppPath(window.location.pathname, window.location.search);
        if (route?.doc || new URLSearchParams(window.location.search).get('doc')) this._showLinkStatus('opening');
    }

    async _restoreURLState() {
        const state = this._readURLState();
        this._pendingLink = null;
        // The view below may take a while too, so the notice comes first.
        if (state.doc) this._showLinkStatus('opening');
        else this._hideLinkStatus();
        this._restoringURLState = true;
        try {
            window.artifactViewer?.dismiss?.({ updateURL: false });
            window.docViewer?.dismiss?.({ updateURL: false });
            this._viewingTaskDetail = null;

            if (state.view === 'tasks') this._applyTaskURLState(state);
            if (state.view === 'config') this._applyConfigURLState(state);
            if (state.view === 'decisions' && state.decision) {
                // decisions.js may load after this restore: it picks the ref up.
                this._pendingDecisionRef = state.decision;
                window.decisionQueue?.openRef(state.decision);
            }

            if (state.view === 'project-detail') {
                const projectId = Number(state.project);
                if (projectId && this.projects.some(p => p.id === projectId)) {
                    this.showProjectDetail(projectId, { updateURL: false });
                } else {
                    this.showView('projects', { updateURL: false });
                }
            } else if (state.view === 'terminal') {
                const session = this.sessions.find(s => s.id === state.session);
                if (session) {
                    await this.openTerminal(session.id, session, null, { updateURL: false });
                } else {
                    this.showView('sessions', { updateURL: false });
                }
            } else {
                this.showView(state.view, { updateURL: false });
            }

            await this._restoreDocumentFromURL(state.doc, state.docVersion);
        } finally {
            this._restoringURLState = false;
            this._initialURLRestored = true;
        }

        // Canonicalize invalid/missing values without adding another history item.
        this._syncURLState({ replace: true });
    }

    _onDocumentURLStateChanged(options = {}) {
        // A viewer opened, or was closed: either way the pending link is settled.
        if (this._pendingLink) {
            if (window.artifactViewer?.getURLState?.() || window.docViewer?.getURLState?.()) this._clearPendingLink();
            else this._abandonPendingLink();
        }
        this._syncURLState(options);
    }

    // An artifact was created or got a new version (events WebSocket).
    handleArtifactUpdated(data) {
        if (!data) return;
        window.artifactViewer?.handleArtifactUpdated(data);
        if (data.session_id) window.hookManager?.fetchSessionDocs(data.session_id);
        if (this.currentView === 'project-detail' && this._detailProject && data.project_id === this._detailProject.id) {
            this.loadProjectArtifacts(this._detailProject.id);
        }
    }

    // Artifacts section of the project detail view.
    async loadProjectArtifacts(projectId) {
        const list = document.getElementById('project-artifacts-list');
        const summary = document.getElementById('project-artifacts-summary');
        if (!list) return;
        let artifacts = [];
        try {
            artifacts = await this.api('GET', `/artifacts?project_id=${projectId}`) || [];
        } catch (e) {
            list.innerHTML = '<div class="meta-empty">Failed to load artifacts</div>';
            return;
        }
        if (this._detailProject?.id !== projectId) return;
        if (summary) summary.textContent = artifacts.length ? `${artifacts.length} artifact${artifacts.length === 1 ? '' : 's'}` : '';
        if (artifacts.length === 0) {
            list.innerHTML = '<div class="meta-empty">No artifacts yet. Agents publish interactive HTML documents here.</div>';
            return;
        }
        list.innerHTML = '';
        for (const artifact of artifacts) {
            const row = document.createElement('button');
            row.type = 'button';
            row.className = 'project-artifacts-row';
            const open = artifact.open_annotations > 0
                ? `<span class="project-artifacts-row-badge" title="Open annotations">${artifact.open_annotations} open</span>` : '';
            row.innerHTML = `
                <span class="project-artifacts-row-title">${this.escapeHtml(artifact.title || 'Artifact')}</span>
                ${open}
                <span class="project-artifacts-row-meta">v${artifact.current_version} · ${this.escapeHtml(this.relativeTime(artifact.updated_at))}</span>
            `;
            row.addEventListener('click', () => window.artifactViewer?.open(artifact.id));
            list.appendChild(row);
        }
    }

    refreshViewData(viewName) {
        switch (viewName) {
            case 'decisions':
                window.decisionQueue?.refresh();
                break;
            case 'projects':
                this.loadProjects();
                break;
            case 'project-detail':
                // Don't refresh on initial navigation - only on explicit refresh
                break;
            case 'sessions':
                this.loadSessions();
                break;
            case 'tasks':
                this.loadAllTasks();
                break;
            case 'config':
                this.loadConfig();
                break;
        }
    }

    // View state preservation
    _captureViewState(viewName) {
        const state = {};
        switch (viewName) {
            case 'projects':
                state.scrollTop = document.getElementById('projects-list')?.scrollTop || 0;
                break;
            case 'sessions':
                state.scrollTop = document.getElementById('sessions-list')?.scrollTop || 0;
                break;
            case 'tasks':
                state.scrollTop = document.getElementById('all-tasks-list')?.scrollTop || 0;
                state.filterStatus = document.getElementById('filter-status')?.value || '';
                state.filterPriority = document.getElementById('filter-priority')?.value || '';
                state.filterProject = document.getElementById('filter-project')?.value || '';
                state.filterSearch = document.getElementById('filter-search')?.value || '';
                state.viewMode = this._allTasksViewMode;
                break;
            case 'config':
                state.scrollTop = document.getElementById('config-content')?.scrollTop || 0;
                state.activeTab = document.querySelector('.tab-btn.active')?.dataset.tab || 'skills';
                state.skillSearch = this._skillSearch || '';
                state.skillFilterCategory = this._skillFilterCategory || '';
                state.skillFilterStatus = this._skillFilterStatus || '';
                break;
            case 'project-detail':
                state.scrollTop = document.getElementById('project-detail-content')?.scrollTop || 0;
                break;
        }
        this._viewState[viewName] = state;
    }

    _restoreViewState(viewName) {
        const state = this._viewState[viewName];
        if (!state) return;
        switch (viewName) {
            case 'tasks': {
                const statusEl = document.getElementById('filter-status');
                if (statusEl) statusEl.value = state.filterStatus || '';
                const priorityEl = document.getElementById('filter-priority');
                if (priorityEl) priorityEl.value = state.filterPriority || '';
                const searchEl = document.getElementById('filter-search');
                if (searchEl) searchEl.value = state.filterSearch || '';
                const projectEl = document.getElementById('filter-project');
                if (projectEl) projectEl.value = state.filterProject || '';
                this._pendingFilterProject = state.filterProject || '';
                if (state.viewMode) {
                    this._allTasksViewMode = state.viewMode;
                    const toggleContainer = document.getElementById('view-mode-toggle');
                    if (toggleContainer) {
                        toggleContainer.querySelectorAll('.view-mode-btn').forEach(b =>
                            b.classList.toggle('active', b.dataset.mode === this._allTasksViewMode)
                        );
                    }
                }
                break;
            }
            case 'config':
                if (state.activeTab) {
                    document.querySelectorAll('.tab-btn').forEach(b => {
                        b.classList.toggle('active', b.dataset.tab === state.activeTab);
                    });
                }
                this._skillSearch = state.skillSearch || '';
                this._skillFilterCategory = state.skillFilterCategory || '';
                this._skillFilterStatus = state.skillFilterStatus || '';
                break;
            case 'project-detail':
                break;
        }
    }

    _restoreScrollTop(elementId, scrollTop) {
        if (!scrollTop) return;
        requestAnimationFrame(() => {
            const el = document.getElementById(elementId);
            if (el) el.scrollTop = scrollTop;
        });
    }

    // --- App-layer tunnel encryption ---

    _initTunnelEncryption() {
        // Check for encryption key from QR pairing (passed via cookie)
        const cookieKey = this._getCookie('dm_enc_key');
        if (cookieKey) {
            localStorage.setItem('dm_encryption_key', cookieKey);
            // Clear the cookie immediately
            document.cookie = 'dm_enc_key=; path=/; max-age=0';
        }

        // Check if we have an encryption key
        const key = localStorage.getItem('dm_encryption_key');
        if (key) {
            this._importEncryptionKey(key);
        }
    }

    async _importEncryptionKey(base64Key) {
        try {
            const keyBytes = Uint8Array.from(atob(base64Key), c => c.charCodeAt(0));
            this._tunnelCryptoKey = await crypto.subtle.importKey(
                'raw', keyBytes, { name: 'AES-GCM' }, false, ['decrypt']
            );
        } catch (e) {
            console.warn('[TUNNEL] Failed to import encryption key:', e);
            this._tunnelCryptoKey = null;
        }
    }

    async _decryptTunnelMessage(encMsg) {
        if (!this._tunnelCryptoKey) {
            throw new Error('No encryption key available');
        }

        const ciphertext = Uint8Array.from(atob(encMsg.data), c => c.charCodeAt(0));
        const iv = Uint8Array.from(atob(encMsg.iv), c => c.charCodeAt(0));

        const plaintext = await crypto.subtle.decrypt(
            { name: 'AES-GCM', iv }, this._tunnelCryptoKey, ciphertext
        );

        return new TextDecoder().decode(plaintext);
    }

    _getCookie(name) {
        const match = document.cookie.match(new RegExp('(^| )' + name + '=([^;]+)'));
        return match ? decodeURIComponent(match[2]) : null;
    }

    // WebSocket
    setupWebSocket() {
        const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
        this.ws = new WebSocket(`${protocol}//${window.location.host}/ws/events`);

        this.ws.onopen = () => {
            this.updateConnectionStatus(true);
            this.ws.send(JSON.stringify({ type: 'subscribe', channel: 'events' }));
        };

        this.ws.onclose = () => {
            this.updateConnectionStatus(false);
            setTimeout(() => this.setupWebSocket(), 3000);
        };

        this.ws.onmessage = async (event) => {
            let data = event.data;

            // Decrypt if app-layer encryption is active
            if (typeof data === 'string' && data.includes('"_encrypted":true')) {
                try {
                    const enc = JSON.parse(data);
                    if (enc._encrypted) {
                        data = await this._decryptTunnelMessage(enc);
                    }
                } catch (e) {
                    // Not encrypted or decryption failed, use raw data
                }
            }

            const msg = JSON.parse(data);
            this.handleWebSocketMessage(msg);
        };

        this.ws.onerror = (error) => {
            console.error('WebSocket error:', error);
        };
    }

    handleWebSocketMessage(msg) {
        switch (msg.type) {
            case 'state_update':
                this.handleStateUpdate(msg.data);
                break;
            case 'notification':
                this.showToast(msg.data.title, msg.data.body, msg.data.type, msg.data.link);
                window.notifBadge?.handleNewNotification(msg.data);
                break;
            case 'notification_count':
                window.notifBadge?.handleCountUpdate(msg.data);
                break;
            case 'sync_progress':
                this.handleSyncProgress(msg.data);
                break;
            case 'ai_proactive':
                this.handleAIProactive(msg.data);
                break;
            case 'chat_doc_card':
                if (msg.data.session_id && this.currentView === 'terminal'
                    && window.terminalManager?.activeSessionId === msg.data.session_id) {
                    this._showSessionDocCard(msg.data);
                    // Refresh the documents list so the button updates
                    window.hookManager?.fetchSessionDocs(msg.data.session_id);
                    // Also inject into structured view if active
                    window.structuredView?.appendDocCard(msg.data.session_id, msg.data);
                } else {
                    window.aiChat?.injectDocCardFromWS(msg.data);
                }
                break;
            case 'ai_suggestion':
                this.handleAIProactive(this._normalizeProactive(msg.data));
                break;
            case 'ping':
                this.ws.send(JSON.stringify({ type: 'pong' }));
                break;
            case 'session_plan_updated':
                if (window.hookManager && msg.data?.session_id) {
                    window.hookManager.fetchPlan(msg.data.session_id);
                }
                break;
            case 'artifact_updated':
                this.handleArtifactUpdated(msg.data);
                break;
            case 'decisions_changed':
                window.decisionQueue?.handleChange(msg.data);
                break;
            case 'artifact_annotations_changed':
                window.artifactViewer?.handleAnnotationsChanged(msg.data);
                if (this.currentView === 'project-detail' && this._detailProject && msg.data?.project_id === this._detailProject.id) {
                    this.loadProjectArtifacts(this._detailProject.id);
                }
                break;
            default:
                // Route hook messages to HookManager
                if (msg.type && msg.type.startsWith('hook_') && window.hookManager) {
                    console.log('[EventsWS] routing hook msg to HookManager:', msg.type, 'session:', msg.data?.session_id);
                    window.hookManager.handleMessage(msg);
                }
                break;
        }
    }

    handleStateUpdate(data) {
        switch (data.entity) {
            case 'project':
                this.loadProjects().then(() => {
                    if (this.currentView === 'project-detail' && this._detailProject) {
                        this.showProjectDetail(this._detailProject.id);
                    }
                });
                break;
            case 'memory_doc':
                if (this.currentView === 'project-detail' && this._detailProject && data.data?.project_id === this._detailProject.id) {
                    this.loadMemoryDoc(this._detailProject.id);
                }
                break;
            case 'session':
                // Handle real-time mode changes without full re-fetch
                if (data.data?.action === 'acp_usage' && data.data?.session_id && data.data?.acp_usage) {
                    // Update ACP usage in cached session data and re-render card stats
                    const sid = data.data.session_id;
                    const sess = this.sessions.find(s => s.id === sid);
                    if (sess) sess.acp_usage = data.data.acp_usage;
                    // Update the stat element in the card if visible
                    const card = document.querySelector(`.session-card[onclick*="${sid}"]`);
                    if (card) {
                        const statsDiv = card.querySelector('.session-card-stats');
                        if (statsDiv && sess) {
                            // Replace ACP stat or append
                            const existing = statsDiv.querySelector('.session-card-stat[title*="Premium"]');
                            const newHtml = this.renderACPUsageStat(sess);
                            if (existing) {
                                existing.outerHTML = newHtml;
                            } else if (newHtml) {
                                statsDiv.insertAdjacentHTML('beforeend', newHtml);
                            }
                        }
                    }
                    break;
                }
                if (data.data?.action === 'mode_changed' && data.data?.session_id && data.data?.mode) {
                    const badge = document.querySelector(`[data-session-mode="${data.data.session_id}"]`);
                    if (badge) {
                        const labels = { plan_mode: 'Plan', executing: 'Exec', idle: 'Idle' };
                        badge.className = `badge badge-mode-${data.data.mode}`;
                        badge.textContent = labels[data.data.mode] || data.data.mode;
                    }
                    break;
                }
                this.loadSessions();
                // Handle session rename (e.g. when dynamically linked to a task)
                if (data.data?.action === 'renamed' && data.data?.session_id && data.data?.name) {
                    const sessionId = data.data.session_id;
                    const newName = data.data.name;
                    window.terminalManager?.renameSession(sessionId, newName);
                    // Update openTabs map so dropdown reads correct name
                    const tabData = this.openTabs.get(sessionId);
                    if (tabData) tabData.sessionName = newName;
                    const tab = document.querySelector(`.terminal-tab[data-session-id="${sessionId}"]`);
                    if (tab) {
                        const nameContainer = tab.querySelector('.terminal-tab-name');
                        if (nameContainer) {
                            const nameText = nameContainer.querySelector('.terminal-tab-name-text');
                            if (nameText) nameText.textContent = newName;
                            else nameContainer.textContent = newName;
                            nameContainer.dataset.fullName = newName;
                        }
                    }
                    // Update mobile session dropdown trigger and task buttons if this is the active session
                    if (window.terminalManager?.activeSessionId === sessionId) {
                        this.updateMobileSessionTrigger(sessionId);
                        this._updateLinkTaskButton(sessionId);
                    }
                }
                break;
            case 'task':
                if (this.currentView === 'project-detail' && this._detailProject && data.data?.project_id === this._detailProject.id) {
                    this.loadProjectTasks(this._detailProject.id);
                }
                if (this.currentView === 'tasks') {
                    this.loadAllTasks();
                }
                // Refresh task detail view if currently viewing the updated task
                if (this._viewingTaskDetail && data.data?.task?.id === this._viewingTaskDetail.taskId) {
                    this.viewTaskDetail(this._viewingTaskDetail.projectId, this._viewingTaskDetail.taskId);
                }
                break;
            case 'task_history':
                // Refresh task detail view if currently viewing the affected task
                if (this._viewingTaskDetail && data.data?.task_id === this._viewingTaskDetail.taskId) {
                    this.viewTaskDetail(this._viewingTaskDetail.projectId, this._viewingTaskDetail.taskId);
                }
                break;
            case 'verification_error':
                // Replace spinner with error message when AI fails to generate verification doc
                if (this._viewingTaskDetail && data.data?.task_id === this._viewingTaskDetail.taskId) {
                    const spinner = document.querySelector('.task-verification-spinner');
                    if (spinner) {
                        spinner.innerHTML = `
                            <div class="verification-error-icon">&#x26A0;</div>
                            <div class="spinner-text" style="color: var(--danger-color, #e74c3c)">Verification document failed</div>
                            <div class="spinner-subtext">${this.escapeHtml(data.data.error || 'Unknown error')}</div>
                        `;
                    }
                }
                break;
            case 'skill':
            case 'mcp':
            case 'agent':
            case 'settings':
                this.loadConfig();
                if (data.entity === 'agent') window.aiChat?.loadAgents();
                break;
            case 'update':
                if (data.data?.action === 'available') {
                    this.showToast('Update Available', `OpenPoet v${data.data.version} is available. Go to Settings to update.`, 'warning');
                } else if (data.data?.action === 'restarting') {
                    this._waitForRestart(data.data.version);
                }
                break;
            case 'tunnel':
                if (data.data) this.updateTunnelUI({ ...this._tunnelStatus, ...data.data });
                break;
            case 'tunnel_devices':
                this.loadTunnelDevices();
                break;
            case 'project_skill':
                if (this.currentView === 'project-detail' && this._detailProject && data.data?.project_id === this._detailProject.id) {
                    this.loadProjectSkills(this._detailProject.id);
                }
                break;
            case 'project_tools':
                if (this.currentView === 'project-detail' && this._detailProject && data.data?.project_id === this._detailProject.id) {
                    this.loadProjectCustomTools(this._detailProject.id);
                }
                break;
            case 'project_mcp':
                if (this.currentView === 'project-detail' && this._detailProject && data.data?.project_id === this._detailProject.id) {
                    this.loadProjectMCPServers(this._detailProject.id);
                }
                break;
        }
    }

    updateConnectionStatus(connected) {
        const status = document.getElementById('connection-status');
        if (status) {
            status.classList.toggle('connected', connected);
            status.querySelector('.status-text').textContent = connected ? 'Connected' : 'Disconnected';
        }
        window.networkFeedback?.onWebSocketChange(connected);
    }

    // API calls
    // Activity bar tracking is handled by the global fetch() interceptor in network-feedback.js.
    async api(method, path, data = null, opts = {}) {
        const timeout = opts.timeout || 30000;

        const controller = new AbortController();
        const timeoutId = setTimeout(() => controller.abort(), timeout);

        try {
            const options = {
                method,
                headers: { 'Content-Type': 'application/json' },
                signal: controller.signal,
            };
            if (data) options.body = JSON.stringify(data);

            const response = await fetch(`/api${path}`, options);
            clearTimeout(timeoutId);

            if (!response.ok) {
                let errorMsg = 'Request failed';
                let retryAfter = null;
                let errorCode = '';
                try {
                    const error = await response.json();
                    errorMsg = error.error || errorMsg;
                    errorCode = error.code || '';
                    retryAfter = error.retry_after || null;
                } catch {
                    try { errorMsg = await response.text(); } catch {}
                }
                const err = new Error(errorMsg);
                err.status = response.status;
                err.retryAfter = retryAfter;
                err.code = errorCode;
                throw err;
            }
            if (response.status === 204) return null;
            return response.json();
        } catch (err) {
            clearTimeout(timeoutId);
            if (err.name === 'AbortError') {
                const timeoutErr = new Error('Request timed out. Check your connection and try again.');
                timeoutErr.status = 0;
                timeoutErr.isTimeout = true;
                throw timeoutErr;
            }
            if (err instanceof TypeError && err.message.includes('fetch')) {
                const netErr = new Error('Network error. Check your connection.');
                netErr.status = 0;
                netErr.isNetworkError = true;
                throw netErr;
            }
            throw err;
        }
    }

    // Load initial data
    async loadInitialData() {
        await Promise.all([
            this.loadProjects(),
            this.loadSessions()
        ]);

        // Now that sessions are loaded, clean up stale dismissed requests and auto-reopen valid ones
        if (window.hookManager) {
            window.hookManager._autoReopenDismissed();
        }

        // Restore background terminal connections first, then let the URL win.
        // The old delayed restore could replace a copied project/session route.
        await this.restoreTabsFromStorage();

        // A link path (/app/artifact/<id>, /app/doc/<id>, ...) becomes the
        // canonical query-string URL, which the restore below then opens.
        this._adoptAppPathRoute();

        // Handle legacy hash links from push notifications. All new navigation
        // is then written back as the canonical query-string URL.
        if (location.hash) {
            this._initialURLRestored = true;
            if (this._handleHashNavigation()) {
                if (!this._pendingLink) this._hideLinkStatus();
                return;
            }
        }

        if (this._hasExplicitURLState()) {
            await this._restoreURLState();
        } else {
            // Preserve the existing local tab-restoration behavior on a bare URL,
            // then make that resolved state shareable.
            this._initialURLRestored = true;
            this._syncURLState({ replace: true });
        }
    }

    // Handle hash-based navigation (from push notification clicks via service worker)
    _handleHashNavigation() {
        const hash = location.hash;
        if (!hash) return false;

        // #session={id} — open terminal for session
        const sessionMatch = hash.match(/^#session=(.+)$/);
        if (sessionMatch) {
            const sessionId = sessionMatch[1];
            history.replaceState(null, '', `${location.pathname}${location.search}`);
            if (window.hookManager) {
                window.hookManager.openSessionWithPendingDialog(sessionId);
            } else {
                this.openTerminal(sessionId);
            }
            return true;
        }

        // #link={encoded_link} — navigate to link (session, project, or doc)
        const linkMatch = hash.match(/^#link=(.+)$/);
        if (linkMatch) {
            let link = '';
            try { link = decodeURIComponent(linkMatch[1]); } catch { link = ''; }
            // Everything but a session (which may have a pending dialog to
            // show) opens the same way a link path does.
            const queryAt = link.indexOf('?');
            const route = OpenPoet.routeFromAppPath(queryAt < 0 ? link : link.slice(0, queryAt), queryAt < 0 ? '' : link.slice(queryAt));
            if (route && !route.session) {
                history.replaceState(null, '', `/?${new URLSearchParams(route).toString()}`);
                this._restoreURLState();
                return true;
            }
            history.replaceState(null, '', `${location.pathname}${location.search}`);
            // Try notifBadge navigator, fallback to direct session open
            if (window.notifBadge) {
                window.notifBadge._navigateToLink(link);
            } else {
                // Direct fallback for session links
                const sessMatch = link.match(/^\/app\/session\/(.+)$/);
                const projectMatch = link.match(/^\/app\/project\/(\d+)$/);
                const docMatch = link.match(/^\/app\/doc\/(.+)$/);
                const artifactMatch = link.match(/^\/app\/artifact\/([a-zA-Z0-9-]+)$/);
                if (sessMatch) {
                    if (window.hookManager) {
                        window.hookManager.openSessionWithPendingDialog(sessMatch[1]);
                    } else {
                        this.openTerminal(sessMatch[1]);
                    }
                } else if (projectMatch) {
                    this.showProjectDetail(Number(projectMatch[1]));
                } else if (artifactMatch) {
                    window.artifactViewer?.open(artifactMatch[1]);
                } else if (docMatch) {
                    window.docViewer?.open(decodeURIComponent(docMatch[1]));
                }
            }
            return true;
        }

        return false;
    }

    // Projects
    async loadProjects() {
        try {
            this.projects = await this.api('GET', '/projects');
            this._allTags = await this.api('GET', '/tags');
            this.renderTagFilterBar();
            this.renderProjects();
            this._restoreScrollTop('projects-list', this._viewState['projects']?.scrollTop);
        } catch (error) {
            this._showApiError(error);
        }
    }

    _renderProjectCard(project) {
        const tags = (project.tags || []);
        const tagChips = tags.map(t =>
            `<span class="tag-chip" style="background:${SafeHTML.color(t.color)}22;color:${SafeHTML.color(t.color)}">${this.escapeHtml(t.name)}</span>`
        ).join('');

        return `
            <div class="card card-clickable" data-project-id="${project.id}" onclick="app.showProjectDetail(${project.id})">
                <div class="card-header">
                    <div>
                        <div class="card-title">${this.escapeHtml(project.name)}</div>
                        <div class="card-subtitle">${this.escapeHtml(project.path)}</div>
                    </div>
                    ${project.backend === 'copilot' ? '<span class="badge badge-copilot">Copilot</span>' : ''}
                    ${project.backend === 'acp' ? '<span class="badge badge-acp">ACP</span>' : ''}
                    ${project.backend === 'codex' ? '<span class="badge badge-codex">Codex</span>' : ''}
                    ${project.backend === 'opencode' ? '<span class="badge badge-opencode">OpenCode</span>' : ''}
                    ${project.backend === 'antigravity' ? '<span class="badge badge-antigravity">Antigravity</span>' : ''}
                    <span class="badge badge-${project.type}">${project.type}</span>
                </div>
                ${tagChips ? `<div class="card-tags">${tagChips}</div>` : ''}
                <div class="card-body">
                    ${project.type === 'remote' ? `
                        <div class="text-muted">
                            ${this.escapeHtml(project.ssh_user?.String || '')}@${this.escapeHtml(project.ssh_host?.String || '')}
                        </div>
                    ` : ''}
                </div>
                <div class="card-actions">
                    <button class="btn btn-primary btn-sm" onclick="event.stopPropagation(); app.startSession(${project.id})">
                        Start Session
                    </button>
                    <button class="btn btn-secondary btn-sm" onclick="event.stopPropagation(); app.editProject(${project.id})">
                        Edit
                    </button>
                    <button class="btn btn-secondary btn-sm" onclick="event.stopPropagation(); app.syncProjectConfig(${project.id})">
                        Sync
                    </button>
                    ${project.type === 'local' ? `
                    <button class="btn btn-secondary btn-sm" onclick="event.stopPropagation(); app.showComposeModal(${project.id})" title="Manage this project's containers">
                        Containers
                    </button>` : ''}
                </div>
            </div>`;
    }

    // ── Container (docker compose) management ───────────────────────────────

    async showComposeModal(projectId) {
        this._composeProjectId = projectId;
        this.showModal('Containers', '<div id="compose-body" class="text-muted">Loading...</div>', `
            <button class="btn btn-secondary" onclick="app.hideModal()">Close</button>
        `);
        await this.refreshComposeStatus();
    }

    async refreshComposeStatus() {
        const body = document.getElementById('compose-body');
        if (!body) return;
        try {
            const status = await this.api('GET', `/projects/${this._composeProjectId}/compose`);
            this._composeStatus = status;
            body.innerHTML = this._renderComposeStatus(status);
        } catch (error) {
            body.innerHTML = `<div style="color:var(--color-danger);font-size:13px;">${this.escapeHtml(error.message || 'Failed to load container status')}</div>`;
        }
    }

    _renderComposeStatus(status) {
        if (status.unsupported) {
            return `<div class="text-muted" style="font-size:13px;">${this.escapeHtml(status.unsupported)}</div>`;
        }
        if (!status.has_compose) {
            return `<div class="text-muted" style="font-size:13px;">This project has no <code>docker-compose.yml</code>. Ask the AI assistant to create one, or add the file yourself.</div>`;
        }

        const notices = [];
        if (!status.docker_ready) {
            notices.push(`<div style="color:var(--color-danger);font-size:13px;margin-bottom:10px;">Docker is not installed or not on PATH on this host.</div>`);
        }
        if (status.lint_error) {
            notices.push(`<div style="color:var(--color-danger);font-size:13px;margin-bottom:10px;">${this.escapeHtml(status.lint_error)}</div>`);
        }
        if (status.status_error) {
            notices.push(`<div style="color:var(--color-warning,#d29922);font-size:12px;margin-bottom:10px;">${this.escapeHtml(status.status_error)}</div>`);
        }

        const pid = status.project_id;
        const approval = status.approved
            ? `<div style="font-size:12px;color:var(--color-success,#4caf50);margin-bottom:10px;">Compose file approved to run (${this.escapeHtml((status.manifest_sha || '').slice(0, 12))}).</div>`
            : `<div style="font-size:12px;margin-bottom:10px;padding:10px;border:1px solid var(--color-border);border-radius:6px;">
                   <strong>Review required.</strong> This compose file has not been approved to run.
                   Starting it executes its contents on this host.
                   <div style="margin-top:8px;display:flex;gap:6px;">
                       <button class="btn btn-sm" onclick="app.showComposeFile()" title="Show the compose file">Review file</button>
                       <button class="btn btn-sm btn-primary" onclick="withLoading(this, () => app.approveCompose())" title="Approve this compose file">Approve</button>
                   </div>
               </div>`;

        const rows = (status.services || []).map(s => `
            <tr>
                <td style="padding:6px 8px;">${this.escapeHtml(s.service || s.name || '')}</td>
                <td style="padding:6px 8px;"><span class="badge badge-${s.state === 'running' ? 'local' : 'remote'}">${this.escapeHtml(s.state || '')}</span></td>
                <td style="padding:6px 8px;font-size:11px;color:var(--color-text-secondary,#999);">${this.escapeHtml(s.ports || '')}</td>
            </tr>`).join('');

        const table = rows
            ? `<div style="overflow-x:auto;"><table style="width:100%;border-collapse:collapse;font-size:12px;">
                   <thead><tr>
                       <th style="text-align:left;padding:6px 8px;">Service</th>
                       <th style="text-align:left;padding:6px 8px;">State</th>
                       <th style="text-align:left;padding:6px 8px;">Ports</th>
                   </tr></thead><tbody>${rows}</tbody></table></div>`
            : `<div class="text-muted" style="font-size:13px;">Nothing running.</div>`;

        return `
            ${notices.join('')}
            ${approval}
            <div style="font-size:11px;color:var(--color-text-secondary,#999);margin-bottom:8px;">Stack: <code>${this.escapeHtml(status.compose_name || '')}</code></div>
            ${table}
            <div style="display:flex;gap:6px;margin-top:12px;flex-wrap:wrap;">
                <button class="btn btn-sm btn-primary" onclick="withLoading(this, () => app.composeAction('up'))" title="Start the containers" ${status.approved && status.docker_ready ? '' : 'disabled'}>Up</button>
                <button class="btn btn-sm" onclick="withLoading(this, () => app.composeAction('restart'))" title="Restart the containers" ${status.docker_ready ? '' : 'disabled'}>Restart</button>
                <button class="btn btn-sm btn-danger" onclick="withLoading(this, () => app.composeAction('down'))" title="Stop and remove the containers" ${status.docker_ready ? '' : 'disabled'}>Down</button>
                <button class="btn btn-sm" onclick="withLoading(this, () => app.showComposeLogs())" title="Show recent container logs" ${status.docker_ready ? '' : 'disabled'}>Logs</button>
                <button class="btn btn-sm" onclick="withLoading(this, () => app.refreshComposeStatus())" title="Refresh container status">Refresh</button>
            </div>
            <pre id="compose-output" style="display:none;margin-top:12px;max-height:260px;overflow:auto;font-size:11px;background:var(--color-bg-tertiary,#0d1117);padding:10px;border-radius:6px;white-space:pre-wrap;"></pre>
        `;
    }

    _showComposeOutput(text) {
        const out = document.getElementById('compose-output');
        if (!out) return;
        out.textContent = text || '(no output)';
        out.style.display = '';
    }

    showComposeFile() {
        this._showComposeOutput(this._composeStatus?.manifest || '(compose file unavailable)');
    }

    async approveCompose() {
        try {
            await this.api('POST', `/projects/${this._composeProjectId}/compose/approve`, {
                content_sha256: this._composeStatus?.manifest_sha || ''
            });
            this.showToast('Approved', 'The compose file is approved to run', 'success');
            await this.refreshComposeStatus();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async composeAction(action) {
        const id = this._composeProjectId;
        // Spelled out per action so the route inventory sees real endpoints
        // instead of one interpolated path.
        const routes = {
            up: `/projects/${id}/compose/up`,
            down: `/projects/${id}/compose/down`,
            restart: `/projects/${id}/compose/restart`,
        };
        const route = routes[action];
        if (!route) return;
        try {
            const result = await this.api('POST', route);
            await this.refreshComposeStatus();
            this._showComposeOutput(result.output);
            this.showToast('Containers', `compose ${action} finished`, 'success');
        } catch (error) {
            await this.refreshComposeStatus();
            this._showComposeOutput(error.message || `compose ${action} failed`);
        }
    }

    async showComposeLogs() {
        try {
            const data = await this.api('GET', `/projects/${this._composeProjectId}/compose/logs?tail=200`);
            this._showComposeOutput(data.logs);
        } catch (error) {
            this._showComposeOutput(error.message || 'Could not read logs');
        }
    }

    renderProjects() {
        const container = document.getElementById('projects-list');
        if (!container) return;

        if (this.projects.length === 0) {
            container.innerHTML = `
                <div class="empty-state">
                    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                        <path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"></path>
                    </svg>
                    <h3>No projects yet</h3>
                    <p>Add your first project to get started</p>
                </div>
            `;
            return;
        }

        const activeTag = this._activeTagFilter || null;
        let filtered = this.projects;
        if (activeTag) {
            filtered = this.projects.filter(p => (p.tags || []).some(t => t.name === activeTag));
        }

        container.innerHTML = filtered.map(p => this._renderProjectCard(p)).join('');
    }

    renderTagFilterBar() {
        const bar = document.getElementById('tag-filter-bar');
        if (!bar) return;

        const tags = this._allTags || [];
        if (tags.length === 0) {
            bar.style.display = 'none';
            return;
        }

        bar.style.display = 'flex';
        const active = this._activeTagFilter || null;

        bar.innerHTML = `
            <span class="tag-filter-chip ${!active ? 'active' : ''}"
                  style="${!active ? 'background: var(--color-primary); color: var(--color-bg); border-color: transparent;' : ''}"
                  onclick="app.filterByTag(null)">All</span>
            ${tags.map(t => `
                <span class="tag-filter-chip ${active === t.name ? 'active' : ''}"
                      style="${active === t.name ? `background:${SafeHTML.color(t.color)}33;color:${SafeHTML.color(t.color)};border-color:${SafeHTML.color(t.color)}` : ''}"
                      onclick="app.filterByTag('${this._escapeAttr(t.name)}')">${this.escapeHtml(t.name)}</span>
            `).join('')}
        `;
    }

    filterByTag(tag) {
        this._activeTagFilter = tag;
        this.renderTagFilterBar();
        this.renderProjects();
    }

    async startSession(projectId) {
        const project = this.projects.find(p => p.id === projectId);
        const projectName = project?.name || 'Session';

        // Step 1: Check for pending tasks and optionally select one
        const taskSelection = await this.showTaskSelectModal(projectId);
        if (taskSelection === false) return; // User cancelled

        // Step 2: If reconnecting to existing active session, just open terminal
        if (taskSelection && taskSelection.reconnect) {
            this.openTerminal(taskSelection.reconnect);
            return;
        }

        if (taskSelection && taskSelection.switchHarness) {
            window.harnessSwitch?.open?.(taskSelection.switchHarness, { openAfterSwitch: true });
            return;
        }

        // Step 2a: Prompt for skip-permissions if project allows it (for new and reopen paths)
        let skipPermissions = false;
        if (project?.dangerously_skip_permissions) {
            const permResult = await this.showSkipPermissionsPrompt();
            if (permResult === false) return; // User cancelled
            skipPermissions = permResult.skipPermissions;
        }

        // Step 2b: If reopening a stopped session, call reopen API then open terminal
        if (taskSelection && taskSelection.reopen) {
            try {
                const sess = await this.api('POST', `/sessions/${taskSelection.reopen}/reopen`, {
                    dangerously_skip_permissions: skipPermissions
                });
                this.showToast('Success', 'Session reopened (continuing conversation)', 'success');
                this.openTerminal(sess.id, sess, sess.name);
            } catch (error) {
                this.showToast('Error', `Failed to reopen session: ${error.message}`, 'error');
            }
            return;
        }

        // Step 3: Determine default session name
        let defaultName;
        let taskId = null;
        if (taskSelection && taskSelection.taskId) {
            taskId = taskSelection.taskId;
            defaultName = `Task: ${taskSelection.taskTitle}`;
        } else {
            defaultName = `${projectName} (${new Date().toLocaleTimeString()})`;
        }

        // Step 4: Create session with optional task_id (name is auto-generated by backend)
        try {
            const payload = { project_id: projectId };
            if (taskId) payload.task_id = taskId;
            if (skipPermissions) payload.dangerously_skip_permissions = true;

            const session = await this.api('POST', '/sessions', payload);

            // Mark this session as recently created (protect from restoreTabsFromStorage)
            this.recentlyCreatedSessions.add(session.id);
            setTimeout(() => this.recentlyCreatedSessions.delete(session.id), 5000);

            this.openTerminal(session.id, session, session.name);
        } catch (error) {
            this._showApiError(error);
        }
    }

    showNewSessionProjectSelect() {
        return new Promise((resolve) => {
            const modal = document.getElementById('project-select-modal');
            const listEl = document.getElementById('project-select-list');
            const cancelBtn = document.getElementById('project-select-cancel');
            const searchInput = document.getElementById('project-select-search');
            const tagsEl = document.getElementById('project-select-tags');

            let resolved = false;
            const finish = (value) => {
                if (resolved) return;
                resolved = true;
                cleanup();
                resolve(value);
            };

            const cleanup = () => {
                modal.classList.add('hidden');
                searchInput.removeEventListener('input', renderFiltered);
                cancelBtn.removeEventListener('click', handleCancel);
                document.removeEventListener('keydown', handleKeydown);
            };

            const handleCancel = () => finish(null);
            const handleKeydown = (e) => {
                if (e.key === 'Escape') finish(null);
            };

            // State
            const projects = this.projects || [];
            const allTags = this._allTags || [];
            let activeTagName = null;

            // Render tag filter chips (single-select, same style as project list page)
            const renderTagChips = () => {
                if (allTags.length === 0) { tagsEl.innerHTML = ''; return; }
                tagsEl.innerHTML = `
                    <span class="tag-filter-chip ${!activeTagName ? 'active' : ''}"
                          style="${!activeTagName ? 'background: var(--color-primary); color: var(--color-bg); border-color: transparent;' : ''}"
                          data-tag="">All</span>
                    ${allTags.map(t => `
                        <span class="tag-filter-chip ${activeTagName === t.name ? 'active' : ''}"
                              style="${activeTagName === t.name ? `background:${SafeHTML.color(t.color)}33;color:${SafeHTML.color(t.color)};border-color:${SafeHTML.color(t.color)}` : ''}"
                              data-tag="${this.escapeHtml(t.name)}">${this.escapeHtml(t.name)}</span>
                    `).join('')}
                `;
                tagsEl.querySelectorAll('.tag-filter-chip').forEach(chip => {
                    chip.addEventListener('click', () => {
                        const tag = chip.dataset.tag || null;
                        activeTagName = (tag === activeTagName) ? null : tag;
                        renderTagChips();
                        renderFiltered();
                    });
                });
            };
            renderTagChips();

            const renderFiltered = () => {
                const query = searchInput.value.trim().toLowerCase();
                const filtered = projects.filter(p => {
                    if (query && !p.name.toLowerCase().includes(query)) return false;
                    if (activeTagName) {
                        const pTagNames = (p.tags || []).map(t => t.name);
                        if (!pTagNames.includes(activeTagName)) return false;
                    }
                    return true;
                });

                if (filtered.length === 0) {
                    listEl.innerHTML = `<div style="text-align:center;padding:20px 0;color:var(--color-text-secondary,#666);font-size:13px;">No projects match your filters.</div>`;
                    return;
                }

                listEl.innerHTML = filtered.map(project => {
                    const typeIcon = project.type === 'remote'
                        ? '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="2" y="3" width="20" height="14" rx="2" ry="2"/><line x1="8" y1="21" x2="16" y2="21"/><line x1="12" y1="17" x2="12" y2="21"/></svg>'
                        : '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"></path></svg>';
                    const pathDisplay = project.type === 'remote'
                        ? `${project.ssh_user?.String || ''}@${project.ssh_host?.String || ''}:${project.path}`
                        : project.path;
                    const tagChips = (project.tags || []).map(t =>
                        `<span class="tag-chip" style="background:${SafeHTML.color(t.color)}22;color:${SafeHTML.color(t.color)}">${this.escapeHtml(t.name)}</span>`
                    ).join('');
                    return `
                        <div class="task-select-item" style="cursor: pointer;" onclick="(() => { document.getElementById('project-select-modal').classList.add('hidden'); app.startSession(${project.id}); })()">
                            <div class="task-select-item-body" style="gap: 2px;">
                                <div class="task-select-item-title" style="display: flex; align-items: center; gap: 6px;">
                                    ${typeIcon}
                                    ${this.escapeHtml(project.name)}
                                    ${tagChips}
                                </div>
                                <div class="task-select-item-meta">
                                    <span>${this.escapeHtml(pathDisplay)}</span>
                                </div>
                            </div>
                        </div>`;
                }).join('');
            };

            // Initialize
            searchInput.value = '';
            modal.classList.remove('hidden');
            cancelBtn.addEventListener('click', handleCancel);
            document.addEventListener('keydown', handleKeydown);
            searchInput.addEventListener('input', renderFiltered);

            if (projects.length === 0) {
                listEl.innerHTML = `
                    <div class="empty-state" style="padding: 24px 0;">
                        <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" style="width: 40px; height: 40px; margin-bottom: 8px; opacity: 0.5;">
                            <path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"></path>
                        </svg>
                        <h3 style="margin: 0 0 4px;">No projects yet</h3>
                        <p style="margin: 0; color: var(--color-text-secondary, #666);">Create a project first to start a session.</p>
                    </div>`;
                return;
            }

            renderFiltered();
            setTimeout(() => searchInput.focus(), 50);
        });
    }


    /**
     * Shows task selection modal before starting a session.
     * @returns {Promise<{taskId,taskTitle}|{reconnect:string}|null|false>}
     *   - {taskId, taskTitle} = task selected
     *   - {reconnect: sessionId} = reconnect to active session
     *   - null = skip (no task)
     *   - false = cancelled
     */
    showTaskSelectModal(projectId) {
        return new Promise(async (resolve) => {
            const modal = document.getElementById('task-select-modal');
            const listEl = document.getElementById('task-select-list');
            const skipBtn = document.getElementById('task-select-skip');
            const cancelBtn = document.getElementById('task-select-cancel');

            let resolved = false;
            const finish = (value) => {
                if (resolved) return;
                resolved = true;
                cleanup();
                resolve(value);
            };

            const cleanup = () => {
                modal.classList.add('hidden');
                skipBtn.removeEventListener('click', handleSkip);
                cancelBtn.removeEventListener('click', handleCancel);
                document.removeEventListener('keydown', handleKeydown);
            };

            const handleSkip = () => finish(null);
            const handleCancel = () => finish(false);
            const handleKeydown = (e) => {
                if (e.key === 'Escape') finish(false);
            };

            // Show modal with loading state
            listEl.innerHTML = '<div class="task-select-loading"><div class="spinner"></div> Loading tasks...</div>';
            modal.classList.remove('hidden');

            skipBtn.addEventListener('click', handleSkip);
            cancelBtn.addEventListener('click', handleCancel);
            document.addEventListener('keydown', handleKeydown);

            try {
                const [allTasks, sessionSummaryRaw] = await Promise.all([
                    this.api('GET', `/projects/${projectId}/tasks`),
                    this.api('GET', `/projects/${projectId}/tasks/session-summary`).catch(() => [])
                ]);

                // Build session summary lookup
                const sessSummary = {};
                (sessionSummaryRaw || []).forEach(s => { sessSummary[s.task_id] = s; });

                // Filter to pending tasks (todo/in_progress), exclude subtasks
                const pendingTasks = (allTasks || []).filter(t =>
                    (t.status === 'todo' || t.status === 'in_progress') && !t.parent_id?.Valid
                );

                if (pendingTasks.length === 0) {
                    finish(null);
                    return;
                }

                // Render task items
                listEl.innerHTML = pendingTasks.map(task => {
                    const priorityClass = `priority-${task.priority || 'medium'}`;
                    const statusLabel = (task.status || 'todo').replace(/_/g, ' ');
                    const descSnippet = task.description
                        ? this.escapeHtml(task.description.substring(0, 60)) + (task.description.length > 60 ? '...' : '')
                        : '';
                    const summary = sessSummary[task.id];
                    const hasActive = summary?.active_count > 0;
                    const hasStopped = !hasActive && summary?.stopped_count > 0;

                    let actionsHtml = '';
                    if (hasActive) {
                        actionsHtml = `
                            <div class="task-select-item-actions">
                                <button class="btn btn-sm btn-success task-select-reconnect" data-session-id="${this.escapeHtml(summary.latest_session)}" title="Reconnect to active session">Reconnect</button>
                                <button class="btn btn-sm btn-secondary task-select-new" data-task-id="${task.id}" data-task-title="${this.escapeHtml(task.title)}" title="Start new session">New</button>
                            </div>`;
                    } else if (hasStopped) {
                        actionsHtml = `
                            <div class="task-select-item-actions">
                                <button class="btn btn-sm btn-warning task-select-reopen" data-session-id="${this.escapeHtml(summary.latest_stopped_session)}" title="Reopen stopped session (continue conversation)">Reopen</button>
                                <button class="btn btn-sm btn-secondary task-select-switch" data-session-id="${this.escapeHtml(summary.latest_stopped_session)}" title="Continue this conversation on another harness">Switch Harness…</button>
                                <button class="btn btn-sm btn-secondary task-select-new" data-task-id="${task.id}" data-task-title="${this.escapeHtml(task.title)}" title="Start fresh session">New</button>
                            </div>`;
                    }

                    return `
                        <div class="task-select-item" data-task-id="${task.id}" data-task-title="${this.escapeHtml(task.title)}" data-project-id="${task.project_id || projectId}" ${hasActive ? 'data-has-active="1"' : ''} ${hasStopped ? 'data-has-stopped="1"' : ''}>
                            <div class="task-priority-indicator ${priorityClass}"></div>
                            <div class="task-select-item-body">
                                <div class="task-select-item-title">${this.escapeHtml(task.title)}</div>
                                <div class="task-select-item-meta">
                                    <span class="task-status-badge badge-${task.status}">${statusLabel}</span>
                                    ${hasActive ? '<span class="badge badge-running">active session</span>' : ''}
                                    ${hasStopped ? '<span class="badge badge-stopped">previous session</span>' : ''}
                                    ${descSnippet ? `<span>${descSnippet}</span>` : ''}
                                </div>
                            </div>
                            <button class="btn-icon task-select-view" data-task-id="${task.id}" data-project-id="${task.project_id || projectId}" title="View task details">
                                <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M1 12s4-8 11-8 11 8 11 8-4 8-11 8-11-8-11-8z"/><circle cx="12" cy="12" r="3"/></svg>
                            </button>
                            ${actionsHtml}
                        </div>`;
                }).join('');

                // Attach click handlers
                listEl.querySelectorAll('.task-select-item').forEach(item => {
                    const hasActive = item.dataset.hasActive === '1';
                    const hasStopped = item.dataset.hasStopped === '1';

                    if (!hasActive && !hasStopped) {
                        // No sessions at all: clicking the row selects the task for a new session
                        item.addEventListener('click', () => {
                            finish({ taskId: parseInt(item.dataset.taskId, 10), taskTitle: item.dataset.taskTitle });
                        });
                    }
                });

                // Reconnect buttons (active sessions)
                listEl.querySelectorAll('.task-select-reconnect').forEach(btn => {
                    btn.addEventListener('click', (e) => {
                        e.stopPropagation();
                        finish({ reconnect: btn.dataset.sessionId });
                    });
                });

                // Reopen buttons (stopped sessions)
                listEl.querySelectorAll('.task-select-reopen').forEach(btn => {
                    btn.addEventListener('click', (e) => {
                        e.stopPropagation();
                        finish({ reopen: btn.dataset.sessionId });
                    });
                });

                listEl.querySelectorAll('.task-select-switch').forEach(btn => {
                    btn.addEventListener('click', (e) => {
                        e.stopPropagation();
                        finish({ switchHarness: btn.dataset.sessionId });
                    });
                });

                // New session buttons (for tasks with active or stopped sessions)
                listEl.querySelectorAll('.task-select-new').forEach(btn => {
                    btn.addEventListener('click', (e) => {
                        e.stopPropagation();
                        finish({ taskId: parseInt(btn.dataset.taskId, 10), taskTitle: btn.dataset.taskTitle });
                    });
                });

                // View task detail buttons
                listEl.querySelectorAll('.task-select-view').forEach(btn => {
                    btn.addEventListener('click', (e) => {
                        e.stopPropagation();
                        this.viewTaskDetail(parseInt(btn.dataset.projectId, 10), parseInt(btn.dataset.taskId, 10));
                    });
                });

            } catch (err) {
                console.warn('Failed to fetch tasks for task-select modal:', err);
                finish(null);
            }
        });
    }

    _setTaskMenuIcon(linked) {
        const icon = document.getElementById('btn-task-menu-icon');
        if (!icon) return;
        if (linked) {
            // Checkmark + box icon (task linked)
            icon.innerHTML = '<path d="M9 11l3 3L22 4"></path><path d="M21 12v7a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h11"></path>';
        } else {
            // Link icon (no task)
            icon.innerHTML = '<path d="M10 13a5 5 0 0 0 7.54.54l3-3a5 5 0 0 0-7.07-7.07l-1.72 1.71"></path><path d="M14 11a5 5 0 0 0-7.54-.54l-3 3a5 5 0 0 0 7.07 7.07l1.71-1.71"></path>';
        }
    }

    async _updateLinkTaskButton(sessionId) {
        const wrapper = document.getElementById('task-menu-wrapper');
        const menuLabel = document.getElementById('btn-task-menu-label');
        const menuBtn = document.getElementById('btn-task-menu');
        const viewItem = document.getElementById('task-menu-view');
        const linkItem = document.getElementById('task-menu-link');
        const unlinkItem = document.getElementById('task-menu-unlink');

        if (!sessionId) {
            if (wrapper) wrapper.style.display = 'none';
            return;
        }

        if (wrapper) wrapper.style.display = '';

        try {
            const task = await this.api('GET', `/sessions/${sessionId}/task`);
            if (viewItem) {
                viewItem.style.display = '';
                viewItem.dataset.projectId = task.project_id;
                viewItem.dataset.taskId = task.id;
            }
            if (menuLabel) menuLabel.textContent = task.title;
            if (menuBtn) menuBtn.title = task.title;
            if (wrapper) wrapper.dataset.linked = '1';
            this._setTaskMenuIcon(true);
            if (linkItem) linkItem.style.display = 'none';
            if (unlinkItem) {
                unlinkItem.style.display = '';
                unlinkItem.dataset.sessionId = sessionId;
            }
        } catch {
            if (viewItem) viewItem.style.display = 'none';
            if (linkItem) linkItem.style.display = '';
            if (unlinkItem) unlinkItem.style.display = 'none';
            if (menuLabel) menuLabel.textContent = 'Link Task';
            if (menuBtn) menuBtn.title = 'Link Task (Ctrl+Shift+L)';
            if (wrapper) wrapper.dataset.linked = '';
            this._setTaskMenuIcon(false);
        }
    }

    async showLinkTaskModal(sessionId) {
        const tabData = this.openTabs.get(sessionId);
        if (!tabData) return;

        const projectId = tabData.projectId;

        const content = `
            <div class="link-task-modal-content">
                <div class="link-task-tabs">
                    <button class="link-task-tab active" data-tab="existing">Select Existing</button>
                    <button class="link-task-tab" data-tab="create">Create New</button>
                </div>
                <div id="link-task-existing" class="link-task-panel">
                    <div id="link-task-list" class="task-select-list">
                        <div class="task-select-loading"><div class="spinner"></div> Loading tasks...</div>
                    </div>
                </div>
                <div id="link-task-create" class="link-task-panel" style="display:none;">
                    <form id="link-task-form">
                        <div style="text-align: right; margin-bottom: 12px;">
                            <button type="button" id="link-task-autofill" class="btn btn-sm btn-secondary" title="Auto-fill fields using AI session analysis">
                                <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" style="margin-right: 4px; vertical-align: -2px;">
                                    <path d="M12 2L15.09 8.26L22 9.27L17 14.14L18.18 21.02L12 17.77L5.82 21.02L7 14.14L2 9.27L8.91 8.26L12 2Z"></path>
                                </svg>
                                Auto-fill with AI
                            </button>
                        </div>
                        <div class="form-group">
                            <label class="form-label">Title *</label>
                            <input type="text" class="form-input" name="title" required placeholder="Task title">
                        </div>
                        <div class="form-group">
                            <div class="hook-input-label-row">
                                <label class="form-label" style="margin-bottom:0">Description</label>
                                <button type="button" class="btn-icon btn-sm hook-voice-btn" id="link-task-desc-voice-btn" title="Voice input">
                                    <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                                        <path d="M12 1a3 3 0 0 0-3 3v8a3 3 0 0 0 6 0V4a3 3 0 0 0-3-3z"></path>
                                        <path d="M19 10v2a7 7 0 0 1-14 0v-2"></path>
                                        <line x1="12" y1="19" x2="12" y2="23"></line>
                                        <line x1="8" y1="23" x2="16" y2="23"></line>
                                    </svg>
                                </button>
                            </div>
                            <textarea class="form-input" name="description" rows="3" placeholder="Optional description"></textarea>
                        </div>
                        <div class="form-group">
                            <label class="form-label">Priority</label>
                            <select class="form-input" name="priority">
                                <option value="low">Low</option>
                                <option value="medium" selected>Medium</option>
                                <option value="high">High</option>
                                <option value="urgent">Urgent</option>
                            </select>
                        </div>
                    </form>
                </div>
            </div>
        `;

        const actions = `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button id="link-task-submit" class="btn btn-primary" disabled>Link Task</button>
        `;

        this.showModal('Link Task to Session', content, actions);

        let selectedTaskId = null;
        let currentTab = 'existing';

        // Tab switching
        document.querySelectorAll('.link-task-tab').forEach(tab => {
            tab.addEventListener('click', () => {
                document.querySelectorAll('.link-task-tab').forEach(t => t.classList.remove('active'));
                tab.classList.add('active');
                currentTab = tab.dataset.tab;

                document.getElementById('link-task-existing').style.display = currentTab === 'existing' ? '' : 'none';
                document.getElementById('link-task-create').style.display = currentTab === 'create' ? '' : 'none';

                const submitBtn = document.getElementById('link-task-submit');
                if (currentTab === 'create') {
                    const titleInput = document.querySelector('#link-task-form input[name="title"]');
                    submitBtn.disabled = !titleInput?.value.trim();
                } else {
                    submitBtn.disabled = !selectedTaskId;
                }
            });
        });

        // Load tasks
        try {
            const tasks = await this.api('GET', `/projects/${projectId}/tasks`);
            const pendingTasks = (tasks || []).filter(t =>
                (t.status === 'todo' || t.status === 'in_progress') && !t.parent_id?.Valid
            );

            const listEl = document.getElementById('link-task-list');
            if (pendingTasks.length === 0) {
                listEl.innerHTML = '<p style="color: var(--color-text-secondary); text-align:center; padding: 20px;">No pending tasks. Switch to "Create New" tab.</p>';
            } else {
                listEl.innerHTML = pendingTasks.map(task => {
                    const priorityClass = `priority-${task.priority || 'medium'}`;
                    const statusLabel = (task.status || 'todo').replace(/_/g, ' ');
                    return `
                        <div class="task-select-item link-task-item" data-task-id="${task.id}">
                            <div class="task-priority-indicator ${priorityClass}"></div>
                            <div class="task-select-item-body">
                                <div class="task-select-item-title">${this.escapeHtml(task.title)}</div>
                                <div class="task-select-item-meta">
                                    <span class="task-status-badge badge-${task.status}">${statusLabel}</span>
                                </div>
                            </div>
                        </div>`;
                }).join('');

                listEl.querySelectorAll('.link-task-item').forEach(item => {
                    item.addEventListener('click', () => {
                        listEl.querySelectorAll('.link-task-item').forEach(i => i.classList.remove('selected'));
                        item.classList.add('selected');
                        selectedTaskId = parseInt(item.dataset.taskId, 10);
                        document.getElementById('link-task-submit').disabled = false;
                    });
                });
            }
        } catch (err) {
            document.getElementById('link-task-list').innerHTML = '<p style="color: var(--color-danger);">Failed to load tasks.</p>';
        }

        // Enable submit for "create" tab based on title input
        const titleInput = document.querySelector('#link-task-form input[name="title"]');
        if (titleInput) {
            titleInput.addEventListener('input', () => {
                if (currentTab === 'create') {
                    document.getElementById('link-task-submit').disabled = !titleInput.value.trim();
                }
            });
        }

        // Auto-fill with AI button
        const autofillBtn = document.getElementById('link-task-autofill');
        const autofillOriginalHTML = autofillBtn?.innerHTML;
        if (autofillBtn) {
            autofillBtn.addEventListener('click', async () => {
                autofillBtn.disabled = true;
                autofillBtn.innerHTML = '<div class="spinner" style="width:14px;height:14px;border-width:2px;margin-right:4px;display:inline-block;vertical-align:-2px;"></div> Analyzing session...';

                try {
                    const result = await this.api('POST', `/sessions/${sessionId}/suggest-task-data`);
                    const form = document.getElementById('link-task-form');
                    if (form && result) {
                        if (result.title && titleInput) {
                            titleInput.value = result.title;
                            titleInput.dispatchEvent(new Event('input'));
                        }
                        const descInput = form.querySelector('[name="description"]');
                        if (result.description && descInput) descInput.value = result.description;
                        const prioritySelect = form.querySelector('[name="priority"]');
                        if (result.priority && prioritySelect) prioritySelect.value = result.priority;
                    }
                    autofillBtn.innerHTML = '<svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" style="margin-right:4px;vertical-align:-2px;"><path d="M20 6L9 17l-5-5"></path></svg> Done!';
                    setTimeout(() => { autofillBtn.disabled = false; autofillBtn.innerHTML = autofillOriginalHTML; }, 2000);
                } catch (err) {
                    autofillBtn.disabled = false;
                    autofillBtn.innerHTML = autofillOriginalHTML;
                    this.showToast('Error', err.message || 'Failed to suggest task data', 'error');
                }
            });
        }

        // Voice input for Description
        const descVoiceBtn = document.getElementById('link-task-desc-voice-btn');
        const descFormInput = document.querySelector('#link-task-form textarea[name="description"]');
        if (descVoiceBtn && descFormInput && window.voiceInput) {
            descVoiceBtn.addEventListener('click', (e) => {
                e.preventDefault();
                e.stopPropagation();
                if (window.voiceInput.isRecording) {
                    window.voiceInput.stopRecording(false);
                    descVoiceBtn.classList.remove('recording');
                    return;
                }
                descVoiceBtn.classList.add('recording');
                window.voiceInput.startRecordingWithCallback((text) => {
                    descVoiceBtn.classList.remove('recording');
                    descFormInput.value = (descFormInput.value ? descFormInput.value + ' ' : '') + text;
                    descFormInput.focus();
                });
            });
        }

        // Submit handler
        document.getElementById('link-task-submit').addEventListener('click', async () => {
            const submitBtn = document.getElementById('link-task-submit');
            submitBtn.disabled = true;
            submitBtn.textContent = 'Linking...';

            try {
                let payload;
                if (currentTab === 'existing' && selectedTaskId) {
                    payload = { task_id: selectedTaskId };
                } else if (currentTab === 'create') {
                    const form = document.getElementById('link-task-form');
                    payload = {
                        task_data: {
                            title: form.querySelector('[name="title"]').value.trim(),
                            description: form.querySelector('[name="description"]').value.trim(),
                            priority: form.querySelector('[name="priority"]').value,
                        }
                    };
                }

                const result = await this.api('POST', `/sessions/${sessionId}/link-task`, payload);
                this.hideModal();
                this._updateLinkTaskButton(sessionId);
                this._showLinkTaskSuccess(result.task.title);
            } catch (error) {
                submitBtn.disabled = false;
                submitBtn.textContent = 'Link Task';
                this._showApiError(error);
            }
        });
    }

    _showLinkTaskSuccess(taskTitle) {
        const container = document.getElementById('toast-container');
        const toast = document.createElement('div');
        toast.className = 'toast toast-success';
        toast.innerHTML = `
            <span class="toast-message"><strong>Linked!</strong> Session linked to "${this.escapeHtml(taskTitle)}"</span>
        `;
        container.appendChild(toast);
        setTimeout(() => toast.remove(), 3000);
    }

    async syncProjectConfig(projectId) {
        this.showSyncModal(projectId);
        try {
            await this.api('POST', `/projects/${projectId}/sync-config`);
        } catch (error) {
            this.updateSyncStep('sync', 'error', error.message);
        }
    }

    showSyncModal(projectId) {
        this._syncProjectId = projectId;
        const steps = [
            { id: 'hooks', label: 'Hook Scripts' },
            { id: 'skills', label: 'Skills' },
            { id: 'mcps', label: 'MCP Servers' },
            { id: 'settings', label: 'Settings' },
            { id: 'memory_doc', label: 'Memory Doc' },
        ];

        const overlay = document.createElement('div');
        overlay.className = 'modal-overlay active';
        overlay.id = 'sync-modal-overlay';
        overlay.innerHTML = `
            <div class="modal sync-modal" style="max-width:400px;">
                <div class="modal-header">
                    <h3>Syncing Configuration</h3>
                </div>
                <div class="modal-body">
                    <div class="sync-modal-steps">
                        ${steps.map(s => `
                            <div class="sync-step" id="sync-step-${s.id}" data-status="pending">
                                <span class="sync-step-icon">
                                    <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                                        <circle cx="12" cy="12" r="10"></circle>
                                    </svg>
                                </span>
                                <span class="sync-step-label">${s.label}</span>
                                <span class="sync-step-detail"></span>
                            </div>
                        `).join('')}
                    </div>
                </div>
                <div class="modal-footer">
                    <button class="btn btn-secondary btn-sm" id="sync-modal-close" style="display:none;" onclick="app.closeSyncModal()">Close</button>
                </div>
            </div>
        `;
        document.body.appendChild(overlay);
    }

    closeSyncModal() {
        const overlay = document.getElementById('sync-modal-overlay');
        if (overlay) overlay.remove();
        this._syncProjectId = null;
    }

    handleSyncProgress(data) {
        if (data.project_id !== this._syncProjectId) return;
        this.updateSyncStep(data.step, data.status, data.detail);
    }

    updateSyncStep(step, status, detail) {
        const stepEl = document.getElementById(`sync-step-${step}`);
        if (!stepEl) return;

        stepEl.dataset.status = status;
        const iconEl = stepEl.querySelector('.sync-step-icon');
        const detailEl = stepEl.querySelector('.sync-step-detail');

        if (detailEl) detailEl.textContent = detail || '';

        if (status === 'running') {
            iconEl.innerHTML = '<span class="sync-spinner"></span>';
        } else if (status === 'done') {
            iconEl.innerHTML = `<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="var(--color-success)" stroke-width="2.5"><path d="M20 6L9 17l-5-5"/></svg>`;
        } else if (status === 'error') {
            iconEl.innerHTML = `<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="var(--color-danger-light)" stroke-width="2.5"><line x1="18" y1="6" x2="6" y2="18"/><line x1="6" y1="6" x2="18" y2="18"/></svg>`;
        }

        // When sync finishes: auto-close on success, show close button on error
        const isFinalStep = step === 'memory_doc' || step === 'sync';
        if (status === 'done' && isFinalStep) {
            // Reload project data to update sync date in the UI
            this.loadProjects().then(() => {
                if (this._detailProject) {
                    this.showProjectDetail(this._detailProject.id);
                }
            });
            // Auto-close modal after a brief pause so the user sees completion
            setTimeout(() => this.closeSyncModal(), 800);
        }
        if (status === 'error') {
            const closeBtn = document.getElementById('sync-modal-close');
            if (closeBtn) closeBtn.style.display = '';
        }
    }

    editProject(projectId) {
        const project = this.projects.find(p => p.id === projectId);
        if (project) this.showProjectModal(project);
    }

    // Project Detail
    showProjectDetail(projectId, options = {}) {
        const project = this.projects.find(p => p.id === projectId);
        if (!project) return;

        this._detailProject = project;

        // Update header
        const titleEl = document.getElementById('project-detail-title');
        const badgeEl = document.getElementById('project-detail-badge');
        if (titleEl) titleEl.textContent = project.name;
        if (badgeEl) {
            badgeEl.textContent = project.type;
            badgeEl.className = `badge badge-${project.type}`;
        }

        // Render detail content
        const container = document.getElementById('project-detail-content');
        if (!container) return;

        const syncDate = project.config_synced_at?.Valid ? this.formatTime(project.config_synced_at.Time) : 'Never synced';
        const createdDate = project.created_at ? this.formatTime(project.created_at) : '—';
        const updatedDate = project.updated_at ? this.formatTime(project.updated_at) : '—';

        let html = `
            <div class="project-detail-card">
                <div class="project-detail-section">
                    <div class="project-detail-section-title">General</div>
                    <div class="project-detail-field">
                        <span class="project-detail-label">Name</span>
                        <span class="project-detail-value">${this.escapeHtml(project.name)}</span>
                    </div>
                    <div class="project-detail-field">
                        <span class="project-detail-label">Path</span>
                        <span class="project-detail-value">${this.escapeHtml(project.path)}</span>
                    </div>
                    <div class="project-detail-field">
                        <span class="project-detail-label">Type</span>
                        <span class="project-detail-value"><span class="badge badge-${project.type}">${project.type}</span></span>
                    </div>
                    ${(project.tags || []).length > 0 ? `
                    <div class="project-detail-field">
                        <span class="project-detail-label">Tags</span>
                        <span class="project-detail-value" style="display:flex;gap:4px;flex-wrap:wrap;">
                            ${project.tags.map(t => `<span class="tag-chip" style="background:${SafeHTML.color(t.color)}22;color:${SafeHTML.color(t.color)}">${this.escapeHtml(t.name)}</span>`).join('')}
                        </span>
                    </div>` : ''}
                </div>
        `;

        if (project.type === 'remote') {
            html += `
                <div class="project-detail-section">
                    <div class="project-detail-section-title">SSH</div>
                    <div class="project-detail-field">
                        <span class="project-detail-label">Host</span>
                        <span class="project-detail-value">${this.escapeHtml(project.ssh_host?.String || '—')}</span>
                    </div>
                    <div class="project-detail-field">
                        <span class="project-detail-label">Port</span>
                        <span class="project-detail-value">${project.ssh_port?.Int64 || 22}</span>
                    </div>
                    <div class="project-detail-field">
                        <span class="project-detail-label">User</span>
                        <span class="project-detail-value">${this.escapeHtml(project.ssh_user?.String || '—')}</span>
                    </div>
                    <div class="project-detail-field">
                        <span class="project-detail-label">Auth Type</span>
                        <span class="project-detail-value">${this.escapeHtml(project.ssh_auth_type?.String || '—')}</span>
                    </div>
                </div>
            `;
        }

        html += `
                <div class="project-detail-section">
                    <div class="project-detail-section-title">Status</div>
                    <div class="project-detail-field">
                        <span class="project-detail-label">Config Sync</span>
                        <span class="project-detail-value">${syncDate}</span>
                    </div>
                    <div class="project-detail-field">
                        <span class="project-detail-label">Created</span>
                        <span class="project-detail-value">${createdDate}</span>
                    </div>
                    <div class="project-detail-field">
                        <span class="project-detail-label">Updated</span>
                        <span class="project-detail-value">${updatedDate}</span>
                    </div>
                </div>

            </div>

            <div class="project-detail-card">
                <div class="project-detail-section">
                    <div class="project-detail-section-title" style="display:flex;align-items:center;justify-content:space-between;">
                        <span>Artifacts</span>
                        <span id="project-artifacts-summary" style="font-size: 11px; color: var(--color-text-muted);"></span>
                    </div>
                    <div id="project-artifacts-list" class="project-tools-list">
                        <div class="meta-empty">Loading...</div>
                    </div>
                </div>
            </div>

            <div class="project-detail-card">
                <div class="project-detail-section">
                    <div class="project-detail-section-title" style="display:flex;align-items:center;justify-content:space-between;">
                        <span>Session Tools</span>
                        <span id="project-tools-summary" style="font-size: 11px; color: var(--color-text-muted);"></span>
                    </div>
                    <div id="project-tools-list" class="project-tools-list">
                        <div class="meta-empty">Loading...</div>
                    </div>
                </div>
            </div>

            <div class="project-detail-card">
                <div class="project-detail-section">
                    <div class="project-detail-section-title" style="display:flex;align-items:center;justify-content:space-between;">
                        <span>Skills</span>
                        <span id="project-skills-summary" style="font-size: 11px; color: var(--color-text-muted);"></span>
                    </div>
                    <div id="project-skills-list" class="project-tools-list">
                        <div class="meta-empty">Loading...</div>
                    </div>
                </div>
            </div>

            <div class="project-detail-card">
                <div class="project-detail-section">
                    <div class="project-detail-section-title" style="display:flex;align-items:center;justify-content:space-between;">
                        <span>Custom Tools</span>
                        <span id="project-custom-tools-summary" style="font-size: 11px; color: var(--color-text-muted);"></span>
                    </div>
                    <div id="project-custom-tools-list" class="project-tools-list">
                        <div class="meta-empty">Loading...</div>
                    </div>
                </div>
            </div>

            <div class="project-detail-card">
                <div class="project-detail-section">
                    <div class="project-detail-section-title" style="display:flex;align-items:center;justify-content:space-between;">
                        <span>Project MCP Servers</span>
                        <span id="project-mcps-summary" style="font-size: 11px; color: var(--color-text-muted);"></span>
                    </div>
                    <div id="project-mcps-list" class="project-tools-list">
                        <div class="meta-empty">Loading...</div>
                    </div>
                </div>
            </div>

            <div class="project-detail-card">
                <div class="project-detail-section">
                    <div class="project-detail-section-title" style="display:flex;align-items:center;justify-content:space-between;">
                        <span>Shared File Access</span>
                        <span id="project-shares-summary" style="font-size: 11px; color: var(--color-text-muted);"></span>
                    </div>
                    <div id="project-shares-list" class="project-tools-list">
                        <div class="meta-empty">Loading...</div>
                    </div>
                </div>
            </div>

            <div class="project-detail-card">
                <div class="project-detail-section">
                    <div class="project-detail-section-title" style="display:flex;align-items:center;justify-content:space-between;">
                        <span>Memory Doc</span>
                        <button class="meta-ai-btn" onclick="app.editMemoryDocWithAI(${project.id})" title="Edit with AI">
                            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                                <path d="M12 2L2 7l10 5 10-5-10-5z"/>
                                <path d="M2 17l10 5 10-5"/>
                                <path d="M2 12l10 5 10-5"/>
                            </svg>
                            Edit with AI
                        </button>
                    </div>
                    <div id="memory-doc-content" class="memory-doc-content">
                        <div class="meta-empty">Loading...</div>
                    </div>
                </div>
            </div>

            <div class="project-detail-card">
                <div class="project-detail-section">
                    <div class="project-tasks-header">
                        <div class="project-detail-section-title">Tasks</div>
                        <div class="project-tasks-summary" id="project-tasks-summary"></div>
                    </div>
                    <div id="project-tasks-list" class="project-tasks-list">
                        <div class="task-empty">Loading...</div>
                    </div>
                    <button class="btn-add-task" onclick="app.showTaskModal(${project.id})" style="margin-top: 8px;">+ Add Task</button>
                </div>
            </div>

            <div class="project-detail-card">
                <div class="project-detail-section">
                    <div class="project-detail-section-title">Token Usage</div>
                    <div class="token-usage-period-selector">
                        <button class="token-usage-period-btn" data-days="7" onclick="app.loadProjectTokenUsage(${project.id}, 7)">7d</button>
                        <button class="token-usage-period-btn active" data-days="30" onclick="app.loadProjectTokenUsage(${project.id}, 30)">30d</button>
                        <button class="token-usage-period-btn" data-days="90" onclick="app.loadProjectTokenUsage(${project.id}, 90)">90d</button>
                    </div>
                    <div id="project-token-usage">
                        <div class="meta-empty">Loading...</div>
                    </div>
                </div>
            </div>
        `;

        container.innerHTML = html;

        // Load memory doc, tasks, tools, skills, and token usage
        this.loadMemoryDoc(project.id);
        this.loadProjectArtifacts(project.id);
        this.loadProjectTools(project.id);
        this.loadProjectSkills(project.id);
        this.loadProjectCustomTools(project.id);
        this.loadProjectMCPServers(project.id);
        this.loadProjectShares(project.id);
        this.loadProjectTasks(project.id);
        this.loadProjectTokenUsage(project.id, 30);

        // Render actions in the fixed bottom bar
        const actionsBar = document.getElementById('project-detail-actions');
        if (actionsBar) {
            actionsBar.innerHTML = `
                <button class="btn btn-primary btn-sm" onclick="app.startSession(${project.id})">
                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                        <polygon points="5 3 19 12 5 21 5 3"></polygon>
                    </svg>
                    Start Session
                </button>
                <button class="btn btn-secondary btn-sm" onclick="window.gitViewer?.open(${project.id})" title="Git History">
                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                        <line x1="6" y1="3" x2="6" y2="15"></line>
                        <circle cx="18" cy="6" r="3"></circle>
                        <circle cx="6" cy="6" r="3"></circle>
                        <path d="M18 9a9 9 0 0 1-9 9"></path>
                    </svg>
                    Git
                </button>
                <button class="btn btn-secondary btn-sm" onclick="app.editProject(${project.id})">
                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                        <path d="M11 4H4a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-7"></path>
                        <path d="M18.5 2.5a2.121 2.121 0 0 1 3 3L12 15l-4 1 1-4 9.5-9.5z"></path>
                    </svg>
                    Edit
                </button>
                <button class="btn btn-secondary btn-sm" onclick="app.syncProjectConfig(${project.id})">
                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                        <polyline points="23 4 23 10 17 10"></polyline>
                        <polyline points="1 20 1 14 7 14"></polyline>
                        <path d="M3.51 9a9 9 0 0 1 14.85-3.36L23 10M1 14l4.64 4.36A9 9 0 0 0 20.49 15"></path>
                    </svg>
                    Sync Config
                </button>
                <button class="btn btn-secondary btn-sm" onclick="app.duplicateProject(${project.id})">
                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                        <rect x="9" y="9" width="13" height="13" rx="2" ry="2"></rect>
                        <path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"></path>
                    </svg>
                    Duplicate
                </button>
                <button class="btn btn-danger btn-sm" onclick="app.deleteProject(${project.id})">
                    <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                        <polyline points="3 6 5 6 21 6"></polyline>
                        <path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"></path>
                    </svg>
                    Delete
                </button>
            `;
        }
        if (this.currentView !== 'project-detail') {
            this.showView('project-detail', { updateURL: false });
        }
        if (options.updateURL !== false) {
            this._abandonPendingLink();
            this._syncURLState();
        }
    }

    async loadMemoryDoc(projectId) {
        const container = document.getElementById('memory-doc-content');
        if (!container) return;
        try {
            const meta = await this.api('GET', `/projects/${projectId}/memory-doc`);
            if (meta.exists && meta.content) {
                const rendered = window.SafeHTML?.markdown(meta.content) ?? this.escapeHtml(meta.content);
                container.innerHTML = `<div class="meta-rendered">${rendered}</div>
                    <div class="meta-info">v${meta.version} &middot; Updated by ${this.escapeHtml(meta.last_updated_by || '?')}</div>`;
            } else {
                container.innerHTML = '<div class="meta-empty">No memory doc yet. Sync the project to load its CLAUDE.md.</div>';
            }
        } catch (e) {
            container.innerHTML = '<div class="meta-empty">Failed to load memory doc.</div>';
        }
    }

    async loadProjectTools(projectId) {
        const container = document.getElementById('project-tools-list');
        const summaryEl = document.getElementById('project-tools-summary');
        if (!container) return;

        try {
            const tools = await this.api('GET', `/projects/${projectId}/tools`);
            const enabled = tools.filter(t => t.enabled);
            const project = this.projects.find(p => p.id === projectId);
            const isInheriting = !project?.tool_policy;

            if (summaryEl) {
                if (isInheriting) {
                    summaryEl.textContent = `Inheriting global (${enabled.length}/${tools.length})`;
                } else if (enabled.length === 0) {
                    summaryEl.textContent = 'No tools enabled (custom)';
                } else if (enabled.length === tools.length) {
                    summaryEl.textContent = `All ${tools.length} tools enabled (custom)`;
                } else {
                    summaryEl.textContent = `${enabled.length}/${tools.length} tools enabled (custom)`;
                }
            }

            const inheritChecked = isInheriting ? 'checked' : '';
            container.innerHTML = `
                <div style="margin-bottom: 8px; padding: 6px 8px; background: var(--color-bg-tertiary); border-radius: 6px; display: flex; align-items: center; gap: 8px;">
                    <label style="display: flex; align-items: center; gap: 6px; cursor: pointer; font-size: 12px;">
                        <input type="checkbox" id="project-tools-inherit" ${inheritChecked} onchange="app._projectInheritChanged(${projectId})">
                        <span>Inherit from global policy</span>
                    </label>
                </div>
                <div id="project-tools-custom" style="${isInheriting ? 'opacity:0.5;pointer-events:none;' : ''}">
                    <div style="margin-bottom: 6px;">
                        <label class="tp-tool-item" style="font-weight:500; cursor:pointer;">
                            <input type="checkbox" id="project-tools-toggle-all" ${enabled.length === tools.length ? 'checked' : ''} onchange="app.projectDetailSelectAll(${projectId}, this.checked)">
                            <span class="tp-tool-name" style="min-width:auto;">Toggle all</span>
                        </label>
                    </div>
                    <div class="project-tools-grid">
                        ${tools.map(t => {
                            const shortDesc = t.description.length > 80 ? t.description.slice(0, 80) + '...' : t.description;
                            return `<label class="tp-tool-item" title="${this.escapeHtml(t.description)}">
                                <input type="checkbox" data-tool="${this.escapeHtml(t.name)}" ${t.enabled ? 'checked' : ''} onchange="app._projectToolChanged(${projectId})">
                                <span class="tp-tool-name">${this.escapeHtml(t.name)}</span>
                                <span class="tp-tool-desc">${this.escapeHtml(shortDesc)}</span>
                            </label>`;
                        }).join('')}
                    </div>
                </div>
                <div class="project-tools-actions" id="project-tools-actions" style="display:none;">
                    <button class="btn btn-sm btn-primary" onclick="withLoading(this, () => app.saveProjectToolsFromDetail(${projectId}))">Save</button>
                    <button class="btn btn-sm btn-secondary" onclick="app.loadProjectTools(${projectId})">Cancel</button>
                    <span style="font-size: 11px; color: var(--color-text-muted);" id="project-tools-dirty">Unsaved changes</span>
                </div>
            `;
            // Hide actions bar initially
            const actions = document.getElementById('project-tools-actions');
            if (actions) actions.style.display = 'none';
        } catch (e) {
            container.innerHTML = '<div class="meta-empty">Failed to load tools.</div>';
        }
    }

    _projectInheritChanged(projectId) {
        const inherit = document.getElementById('project-tools-inherit')?.checked;
        const customDiv = document.getElementById('project-tools-custom');
        if (customDiv) {
            customDiv.style.opacity = inherit ? '0.5' : '1';
            customDiv.style.pointerEvents = inherit ? 'none' : '';
        }
        this._projectToolChanged(projectId);
    }

    projectDetailSelectAll(projectId, checked) {
        document.querySelectorAll('#project-tools-list input[data-tool]').forEach(cb => cb.checked = checked);
        this._projectToolChanged(projectId);
    }

    _projectToolChanged(projectId) {
        const actions = document.getElementById('project-tools-actions');
        if (actions) actions.style.display = 'flex';
    }

    async saveProjectToolsFromDetail(projectId) {
        const inherit = document.getElementById('project-tools-inherit')?.checked;

        let policy;
        if (inherit) {
            // Inherit from global — clear project override
            policy = '';
        } else {
            // Custom project policy
            const checkboxes = document.querySelectorAll('#project-tools-list input[data-tool]');
            const all = Array.from(checkboxes);
            const checked = all.filter(cb => cb.checked);

            if (checked.length === all.length) {
                policy = JSON.stringify({ mode: 'allow_all' });
            } else if (checked.length === 0) {
                policy = JSON.stringify({ mode: 'deny_all' });
            } else if (checked.length <= all.length / 2) {
                const allowed = checked.map(cb => cb.dataset.tool);
                policy = JSON.stringify({ mode: 'deny_all', allowed });
            } else {
                const unchecked = all.filter(cb => !cb.checked);
                const denied = unchecked.map(cb => cb.dataset.tool);
                policy = JSON.stringify({ mode: 'allow_all', denied });
            }
        }

        try {
            await this.api('PUT', `/projects/${projectId}/tool-policy`, { tool_policy: policy });
            // Refresh projects list to pick up change
            await this.loadProjects();
            this.showToast('Success', 'Tool policy updated', 'success');
            // Reload to reflect saved state
            this.loadProjectTools(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    // --- Project Skills ---

    async loadProjectSkills(projectId) {
        const container = document.getElementById('project-skills-list');
        const summaryEl = document.getElementById('project-skills-summary');
        if (!container) return;

        try {
            const data = await this.api('GET', `/projects/${projectId}/skills`);
            const { skill_policy, global_skills, project_skills } = data;
            const isInheriting = skill_policy !== 'custom';

            // Summary
            if (summaryEl) {
                const enabledGlobal = global_skills.filter(s => s.project_enabled).length;
                const enabledProject = (project_skills || []).filter(s => s.enabled).length;
                const total = enabledGlobal + enabledProject;
                if (isInheriting) {
                    summaryEl.textContent = `Inheriting global (${enabledGlobal} global${enabledProject ? ` + ${enabledProject} project` : ''})`;
                } else {
                    summaryEl.textContent = `${total} active (${enabledGlobal} global + ${enabledProject} project)`;
                }
            }

            // Build map of project skills by name to detect overrides
            const psMap = {};
            (project_skills || []).forEach(ps => { psMap[ps.name] = ps; });
            // Build set of global skill names for reverse lookup
            const globalNameSet = new Set(global_skills.map(s => s.name));

            const inheritChecked = isInheriting ? 'checked' : '';
            container.innerHTML = `
                <div style="margin-bottom: 8px; padding: 6px 8px; background: var(--color-bg-tertiary); border-radius: 6px;">
                    <label style="display: flex; align-items: center; gap: 6px; cursor: pointer; font-size: 12px;">
                        <input type="checkbox" id="project-skills-inherit" ${inheritChecked} onchange="app._projectSkillInheritChanged(${projectId})">
                        <span>Inherit from global config</span>
                    </label>
                </div>
                <div id="project-skills-global" style="${isInheriting ? 'opacity:0.5;pointer-events:none;' : ''}">
                    ${global_skills.length ? `
                        <div style="margin-bottom: 6px;">
                            <label class="tp-tool-item" style="font-weight:500; cursor:pointer;">
                                <input type="checkbox" id="project-skills-toggle-all"
                                    ${global_skills.every(s => s.project_enabled) ? 'checked' : ''}
                                    onchange="app._projectSkillToggleAll(${projectId}, this.checked)">
                                <span class="tp-tool-name" style="min-width:auto;">Toggle all</span>
                            </label>
                        </div>
                        <div class="project-tools-grid">
                            ${global_skills.map(s => {
                                const shortDesc = (s.category || 'No category');
                                const hasOverride = psMap[s.name];
                                const customizeBtn = hasOverride
                                    ? `<span style="font-size:10px;color:var(--color-success);white-space:nowrap;" title="Using project-specific version">Customized</span>`
                                    : `<button class="btn btn-sm btn-secondary" style="font-size:10px;padding:1px 6px;white-space:nowrap;" onclick="event.preventDefault();app.customizeGlobalSkill(${projectId}, ${s.id})" title="Create project-specific version">Customize</button>`;
                                return `<label class="tp-tool-item" title="${this.escapeHtml(s.name)}" style="flex-wrap:wrap;">
                                    <input type="checkbox" data-skill-id="${s.id}" ${s.project_enabled ? 'checked' : ''} onchange="app._projectSkillChanged(${projectId})">
                                    <span class="tp-tool-name" style="min-width:auto;">${this.escapeHtml(s.name)}</span>
                                    <span class="tp-tool-desc" style="flex:1;">${this.escapeHtml(shortDesc)}</span>
                                    ${customizeBtn}
                                </label>`;
                            }).join('')}
                        </div>
                    ` : '<div class="meta-empty" style="margin: 4px 0;">No global skills configured.</div>'}
                </div>
                <div class="project-tools-actions" id="project-skills-actions" style="display:none;">
                    <button class="btn btn-sm btn-primary" onclick="withLoading(this, () => app.saveProjectSkillConfig(${projectId}))">Save</button>
                    <button class="btn btn-sm btn-secondary" onclick="app.loadProjectSkills(${projectId})">Cancel</button>
                    <span style="font-size: 11px; color: var(--color-text-muted);">Unsaved changes</span>
                </div>
                <div style="margin-top: 12px; border-top: 1px solid var(--color-border); padding-top: 10px;">
                    <div style="display:flex;align-items:center;justify-content:space-between;margin-bottom: 8px;">
                        <span style="font-size: 12px; font-weight: 500;">Project Skills</span>
                        <button class="btn btn-sm btn-secondary" onclick="app.showProjectSkillModal(${projectId})">+ Add</button>
                    </div>
                    <div id="project-skills-local-list">
                        ${(project_skills || []).length ? (project_skills || []).map(ps => {
                            const matchesGlobal = globalNameSet.has(ps.name);
                            const overrideBadge = matchesGlobal
                                ? `<span style="font-size:9px;background:var(--color-primary);color:white;padding:0 4px;border-radius:3px;margin-left:4px;">override</span>`
                                : '';
                            const deleteBtn = matchesGlobal
                                ? `<button class="btn btn-sm btn-secondary" onclick="app.resetProjectSkill(${projectId}, ${ps.id}, '${this._escapeAttr(ps.name)}')" title="Reset to global version">Reset</button>`
                                : `<button class="btn btn-sm btn-danger" onclick="app.deleteProjectSkill(${projectId}, ${ps.id}, '${this._escapeAttr(ps.name)}')" title="Delete">Del</button>`;
                            return `
                            <div class="tp-tool-item" style="justify-content: space-between;">
                                <div style="display:flex;align-items:center;gap:6px;flex:1;min-width:0;">
                                    <input type="checkbox" ${ps.enabled ? 'checked' : ''} onchange="app.toggleProjectSkill(${projectId}, ${ps.id}, this.checked)">
                                    <span class="tp-tool-name" style="cursor:pointer;" onclick="app.showProjectSkillModal(${projectId}, ${ps.id})">${this.escapeHtml(ps.name)}</span>${overrideBadge}
                                    <span class="tp-tool-desc">${this.escapeHtml(ps.category || '')}</span>
                                </div>
                                <div style="display:flex;gap:4px;flex-shrink:0;">
                                    <button class="btn btn-sm btn-secondary" onclick="app.showProjectSkillModal(${projectId}, ${ps.id})" title="Edit">Edit</button>
                                    ${deleteBtn}
                                </div>
                            </div>`;
                        }).join('') : '<div class="meta-empty">No project-specific skills.</div>'}
                    </div>
                </div>
            `;
            // Hide actions bar initially
            const actions = document.getElementById('project-skills-actions');
            if (actions) actions.style.display = 'none';
        } catch (e) {
            container.innerHTML = '<div class="meta-empty">Failed to load skills.</div>';
        }
    }

    _projectSkillInheritChanged(projectId) {
        const inherit = document.getElementById('project-skills-inherit')?.checked;
        const globalDiv = document.getElementById('project-skills-global');
        if (globalDiv) {
            globalDiv.style.opacity = inherit ? '0.5' : '1';
            globalDiv.style.pointerEvents = inherit ? 'none' : '';
        }
        this._projectSkillChanged(projectId);
    }

    _projectSkillToggleAll(projectId, checked) {
        document.querySelectorAll('#project-skills-list input[data-skill-id]').forEach(cb => cb.checked = checked);
        this._projectSkillChanged(projectId);
    }

    _projectSkillChanged(projectId) {
        const actions = document.getElementById('project-skills-actions');
        if (actions) actions.style.display = 'flex';
    }

    async saveProjectSkillConfig(projectId) {
        const inherit = document.getElementById('project-skills-inherit')?.checked;

        const overrides = [];
        if (!inherit) {
            document.querySelectorAll('#project-skills-list input[data-skill-id]').forEach(cb => {
                overrides.push({
                    skill_id: parseInt(cb.dataset.skillId),
                    enabled: cb.checked
                });
            });
        }

        try {
            await this.api('PUT', `/projects/${projectId}/skill-config`, { inherit, overrides });
            await this.loadProjects();
            this.showToast('Success', 'Skill config updated', 'success');
            this.loadProjectSkills(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async showProjectSkillModal(projectId, skillId, prefill) {
        let skill = null;
        if (skillId) {
            const data = await this.api('GET', `/projects/${projectId}/skills`);
            skill = (data.project_skills || []).find(s => s.id === skillId);
        }

        const isEdit = !!skill;
        const isCustomize = !!prefill;
        const title = isEdit ? 'Edit Project Skill' : (isCustomize ? 'Customize Skill for Project' : 'New Project Skill');

        const nameVal = skill?.name || prefill?.name || '';
        const contentVal = skill?.content || prefill?.content || '';
        const categoryVal = skill?.category || prefill?.category || '';

        const modal = document.createElement('div');
        modal.className = 'modal-overlay active';
        modal.onclick = (e) => { if (e.target === modal) modal.remove(); };
        modal.innerHTML = `
            <div class="modal-container" style="max-width: 600px;">
                <div class="modal-header">
                    <div class="modal-title">${title}</div>
                    <button class="modal-close" onclick="this.closest('.modal-overlay').remove()">&times;</button>
                </div>
                <div class="modal-body">
                    ${isCustomize ? `<div style="background: var(--color-bg-tertiary); padding: 8px; border-radius: 4px; margin-bottom: 12px; font-size: 11px; color: var(--color-text-secondary);">
                        Creating a project-specific version of <strong>${this.escapeHtml(prefill.name)}</strong>. Edit the content below — the global version will be overridden for this project.
                    </div>` : ''}
                    <div class="form-group">
                        <label>Name</label>
                        <input type="text" id="ps-modal-name" class="form-input" value="${this.escapeHtml(nameVal)}" placeholder="skill-name (lowercase, hyphens)" ${isCustomize ? 'readonly style="opacity:0.6;"' : ''}>
                    </div>
                    <div class="form-group">
                        <label>Category</label>
                        <input type="text" id="ps-modal-category" class="form-input" value="${this.escapeHtml(categoryVal)}" placeholder="e.g. coding, testing">
                    </div>
                    <div class="form-group">
                        <label>Content (Markdown)</label>
                        <textarea id="ps-modal-content" class="form-input" rows="12" style="font-family: monospace; font-size: 12px;">${this.escapeHtml(contentVal)}</textarea>
                    </div>
                    ${isCustomize ? `<button class="btn btn-sm btn-secondary" style="width:100%;" onclick="app.discussSkillWithAI(${projectId}, ${prefill.id})">
                        Discuss customization with AI
                    </button>` : ''}
                </div>
                <div class="modal-footer">
                    <button class="btn btn-secondary" onclick="this.closest('.modal-overlay').remove()">Cancel</button>
                    <button class="btn btn-primary" onclick="withLoading(this, () => app.saveProjectSkill(${projectId}, ${skillId || 'null'}))">${isEdit ? 'Save' : 'Create'}</button>
                </div>
            </div>
        `;
        document.body.appendChild(modal);
    }

    async saveProjectSkill(projectId, skillId) {
        const name = document.getElementById('ps-modal-name')?.value?.trim();
        const content = document.getElementById('ps-modal-content')?.value || '';
        const category = document.getElementById('ps-modal-category')?.value?.trim() || '';

        if (!name) {
            this.showToast('Error', 'Name is required', 'error');
            return;
        }

        try {
            if (skillId) {
                await this.api('PUT', `/projects/${projectId}/skills/${skillId}`, { name, content, category });
            } else {
                await this.api('POST', `/projects/${projectId}/skills`, { name, content, category });
            }
            document.querySelector('.modal-overlay.active')?.remove();
            this.showToast('Success', skillId ? 'Skill updated' : 'Skill created', 'success');
            this.loadProjectSkills(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async toggleProjectSkill(projectId, skillId, enabled) {
        try {
            await this.api('PUT', `/projects/${projectId}/skills/${skillId}`, { enabled });
        } catch (e) {
            this.showToast('Error', e.message, 'error');
            this.loadProjectSkills(projectId);
        }
    }

    async deleteProjectSkill(projectId, skillId, name) {
        if (!confirm(`Delete project skill "${name}"?`)) return;
        try {
            await this.api('DELETE', `/projects/${projectId}/skills/${skillId}`);
            this.showToast('Success', 'Skill deleted', 'success');
            this.loadProjectSkills(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async customizeGlobalSkill(projectId, globalSkillId) {
        try {
            const data = await this.api('GET', `/projects/${projectId}/skills`);
            const globalSkill = data.global_skills.find(s => s.id === globalSkillId);
            if (!globalSkill) {
                this.showToast('Error', 'Global skill not found', 'error');
                return;
            }
            this.showProjectSkillModal(projectId, null, {
                id: globalSkillId,
                name: globalSkill.name,
                content: globalSkill.content,
                category: globalSkill.category
            });
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async resetProjectSkill(projectId, skillId, name) {
        if (!confirm(`Reset "${name}" to the global version? The project-specific customization will be removed.`)) return;
        try {
            await this.api('DELETE', `/projects/${projectId}/skills/${skillId}`);
            this.showToast('Success', `"${name}" reset to global version`, 'success');
            this.loadProjectSkills(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async discussSkillWithAI(projectId, skillId) {
        if (!window.aiChat) {
            this.showToast('Error', 'AI Chat not available', 'error');
            return;
        }
        // Close the modal
        document.querySelector('.modal-overlay.active')?.remove();
        try {
            const result = await this.api('POST', '/ai/initiate-skill-customization', {
                project_id: projectId,
                skill_id: skillId,
            });
            if (result?.conversation_id) {
                window.aiChat.open();
                window.aiChat.loadConversation(result.conversation_id);
            }
        } catch (e) {
            this.showToast('Error', 'Failed to start AI discussion', 'error');
        }
    }

    // --- End Project Skills ---

    // --- Project Custom Tools ---

    async loadProjectCustomTools(projectId) {
        const container = document.getElementById('project-custom-tools-list');
        const summaryEl = document.getElementById('project-custom-tools-summary');
        if (!container) return;

        try {
            const tools = await this.api('GET', `/projects/${projectId}/custom-tools`) || [];

            if (summaryEl) {
                const enabled = tools.filter(t => t.enabled).length;
                summaryEl.textContent = tools.length ? `${enabled} active` : 'None';
            }

            container.innerHTML = `
                <div style="font-size: 11px; color: var(--color-text-muted); margin-bottom: 8px;">
                    Custom shell commands the AI assistant can execute in your project. Parameters are passed as TOOL_NAME environment variables.
                </div>
                <div id="project-custom-tools-items">
                    ${tools.length ? tools.map(t => `
                        <div class="tp-tool-item" style="justify-content: space-between;">
                            <div style="display:flex;align-items:center;gap:6px;flex:1;min-width:0;">
                                <input type="checkbox" ${t.enabled ? 'checked' : ''} onchange="app.toggleProjectCustomTool(${projectId}, ${t.id}, this.checked)">
                                <span class="tp-tool-name" style="cursor:pointer;" onclick="app.showProjectCustomToolModal(${projectId}, ${t.id})">${this.escapeHtml(t.name)}</span>
                                <span class="tp-tool-desc" style="flex:1;"><code style="font-size:11px;">${this.escapeHtml(t.command)}</code></span>
                                ${t.confirm ? '<span style="font-size:10px;color:var(--color-warning);margin-left:4px;" title="Requires confirmation">&#x1f512;</span>' : ''}
                            </div>
                            <div style="display:flex;gap:4px;flex-shrink:0;">
                                <button class="btn btn-sm btn-secondary" onclick="app.showProjectCustomToolModal(${projectId}, ${t.id})" title="Edit">Edit</button>
                                <button class="btn btn-sm btn-danger" onclick="app.deleteProjectCustomTool(${projectId}, ${t.id}, '${this._escapeAttr(t.name)}')" title="Delete">Del</button>
                            </div>
                        </div>
                    `).join('') : '<div class="meta-empty">No custom tools defined.</div>'}
                </div>
                <button class="btn btn-sm btn-secondary" style="margin-top: 8px;" onclick="app.showProjectCustomToolModal(${projectId})">+ Add Tool</button>
            `;
        } catch (e) {
            container.innerHTML = '<div class="meta-empty">Failed to load custom tools.</div>';
        }
    }

    async showProjectCustomToolModal(projectId, toolId) {
        let tool = null;
        if (toolId) {
            const tools = await this.api('GET', `/projects/${projectId}/custom-tools`);
            tool = tools.find(t => t.id === toolId);
        }

        const isEdit = !!tool;
        const title = isEdit ? 'Edit Custom Tool' : 'New Custom Tool';

        const content = `
            <form id="project-custom-tool-form">
                <div class="form-group">
                    <label class="form-label">Name</label>
                    <input type="text" class="form-input" name="name" value="${this.escapeHtml(tool?.name || '')}" required placeholder="e.g. run_tests">
                    <div style="font-size:11px;color:var(--color-text-muted);">Alphanumeric and underscores. The AI will call this as "custom_name".</div>
                </div>
                <div class="form-group">
                    <label class="form-label">Description</label>
                    <input type="text" class="form-input" name="description" value="${this.escapeHtml(tool?.description || '')}" placeholder="What does this tool do?">
                </div>
                <div class="form-group">
                    <label class="form-label">Command</label>
                    <input type="text" class="form-input" name="command" value="${this.escapeHtml(tool?.command || '')}" required placeholder="e.g. make test">
                    <div style="font-size:11px;color:var(--color-text-muted);">Shell command. Parameters available as $TOOL_PARAM_NAME env vars.</div>
                </div>
                <div class="form-group">
                    <label class="form-label">Parameters (JSON)</label>
                    <textarea class="form-input" name="parameters" rows="3" placeholder='{"filter": {"type": "string", "description": "Test filter", "required": false}}'>${this.escapeHtml(tool?.parameters || '{}')}</textarea>
                </div>
                <div class="form-group">
                    <label class="form-label">Working Directory</label>
                    <input type="text" class="form-input" name="working_dir" value="${this.escapeHtml(tool?.working_dir || '')}" placeholder="Relative to project root (empty = root)">
                </div>
                <div class="form-group" style="display:flex;align-items:center;gap:8px;">
                    <input type="checkbox" name="confirm" ${tool?.confirm ? 'checked' : ''}>
                    <label class="form-label" style="margin:0;">Require confirmation before execution</label>
                </div>
            </form>
        `;

        const actions = `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button class="btn btn-primary" onclick="withLoading(this, () => app.saveProjectCustomTool(${projectId}, ${toolId || 'null'}))">${isEdit ? 'Save' : 'Create'}</button>
        `;

        this.showModal(title, content, actions);
    }

    async saveProjectCustomTool(projectId, toolId) {
        const form = document.getElementById('project-custom-tool-form');
        const data = {
            name: form.querySelector('input[name="name"]').value.trim(),
            description: form.querySelector('input[name="description"]').value.trim(),
            command: form.querySelector('input[name="command"]').value.trim(),
            parameters: form.querySelector('textarea[name="parameters"]').value.trim() || '{}',
            working_dir: form.querySelector('input[name="working_dir"]').value.trim(),
            confirm: form.querySelector('input[name="confirm"]').checked,
        };

        if (!data.name || !data.command) {
            this.showToast('Error', 'Name and command are required', 'error');
            return;
        }

        // Validate parameters JSON
        try {
            JSON.parse(data.parameters);
        } catch (e) {
            this.showToast('Error', 'Parameters must be valid JSON', 'error');
            return;
        }

        try {
            if (toolId) {
                await this.api('PUT', `/projects/${projectId}/custom-tools/${toolId}`, data);
            } else {
                await this.api('POST', `/projects/${projectId}/custom-tools`, data);
            }
            this.hideModal();
            this.showToast('Success', toolId ? 'Tool updated' : 'Tool created', 'success');
            this.loadProjectCustomTools(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async toggleProjectCustomTool(projectId, toolId, enabled) {
        try {
            await this.api('PUT', `/projects/${projectId}/custom-tools/${toolId}`, { enabled });
        } catch (e) {
            this.showToast('Error', e.message, 'error');
            this.loadProjectCustomTools(projectId);
        }
    }

    async deleteProjectCustomTool(projectId, toolId, name) {
        if (!confirm(`Delete custom tool "${name}"?`)) return;
        try {
            await this.api('DELETE', `/projects/${projectId}/custom-tools/${toolId}`);
            this.showToast('Success', 'Tool deleted', 'success');
            this.loadProjectCustomTools(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    // --- End Project Custom Tools ---

    // --- Project MCP Servers ---

    async loadProjectMCPServers(projectId) {
        const container = document.getElementById('project-mcps-list');
        const summaryEl = document.getElementById('project-mcps-summary');
        if (!container) return;

        try {
            const data = await this.api('GET', `/projects/${projectId}/mcp-servers`);
            const { project_mcp_servers } = data;
            const servers = project_mcp_servers || [];

            if (summaryEl) {
                const enabled = servers.filter(m => m.enabled).length;
                summaryEl.textContent = servers.length ? `${enabled} active` : 'None';
            }

            container.innerHTML = `
                <div style="font-size: 11px; color: var(--color-text-muted); margin-bottom: 8px;">
                    Project-specific MCP servers are injected into sessions for this project only. They override global servers with the same name.
                </div>
                <div id="project-mcps-items">
                    ${servers.length ? servers.map(m => `
                        <div class="tp-tool-item" style="justify-content: space-between;">
                            <div style="display:flex;align-items:center;gap:6px;flex:1;min-width:0;">
                                <input type="checkbox" ${m.enabled ? 'checked' : ''} onchange="app.toggleProjectMCPServer(${projectId}, ${m.id}, this.checked)">
                                <span class="tp-tool-name" style="cursor:pointer;" onclick="app.showProjectMCPServerModal(${projectId}, ${m.id})">${this.escapeHtml(m.name)}</span>
                                <span class="tp-tool-desc" style="flex:1;"><code style="font-size:11px;">${this.escapeHtml(m.command)}</code></span>
                            </div>
                            <div style="display:flex;gap:4px;flex-shrink:0;">
                                <button class="btn btn-sm btn-secondary" onclick="app.showProjectMCPServerModal(${projectId}, ${m.id})" title="Edit">Edit</button>
                                <button class="btn btn-sm btn-danger" onclick="app.deleteProjectMCPServer(${projectId}, ${m.id}, '${this._escapeAttr(m.name)}')" title="Delete">Del</button>
                            </div>
                        </div>
                    `).join('') : '<div class="meta-empty">No project-specific MCP servers.</div>'}
                </div>
                <button class="btn btn-sm btn-secondary" style="margin-top: 8px;" onclick="app.showProjectMCPServerModal(${projectId})">+ Add MCP Server</button>
                <div id="project-browser-profiles" style="margin-top: 16px;"></div>
            `;
            this.loadBrowserProfiles(projectId);
        } catch (e) {
            container.innerHTML = '<div class="meta-empty">Failed to load MCP servers.</div>';
        }
    }

    // --- Browser profiles (one Playwright MCP server per browser account) ---

    async loadBrowserProfiles(projectId) {
        const container = document.getElementById('project-browser-profiles');
        if (!container) return;
        try {
            const data = await this.api('GET', `/projects/${projectId}/browser-profiles`);
            const profiles = data.browser_profiles || [];
            const defaultProfile = data.default_profile || '';
            this._browserProfiles = profiles;
            container.innerHTML = `
                <div class="form-label" style="margin-bottom: 4px;">Browser profiles</div>
                <div style="font-size: 11px; color: var(--color-text-muted); margin-bottom: 8px;">
                    Each enabled profile becomes its own MCP server (playwright-&lt;name&gt;), so a session picks the browser account by the server it calls. While any profile is enabled, the plain "playwright" server is only the default profile. A shared profile reaches every project on the same host.
                </div>
                ${profiles.length ? profiles.map(p => `
                    <div class="tp-tool-item" style="justify-content: space-between;">
                        <div style="display:flex;align-items:center;gap:6px;flex:1;min-width:0;">
                            <input type="checkbox" ${p.enabled ? 'checked' : ''} ${p.inherited ? 'disabled title="Shared by another project on this host; change it there"' : `title="Enable profile" onchange="app.toggleBrowserProfile(${projectId}, ${p.id}, this.checked)"`}>
                            <span class="tp-tool-name" ${p.inherited ? '' : `style="cursor:pointer;" onclick="app.showBrowserProfileModal(${projectId}, ${p.id})"`}>${this.escapeHtml(p.mcp_server)}</span>
                            <span class="tp-tool-desc" style="flex:1;min-width:0;overflow:hidden;text-overflow:ellipsis;">
                                ${p.mode === 'extension'
                                    ? `extension${p.profile_dir_name ? ` · ${this.escapeHtml(p.profile_dir_name)}` : ''}${p.has_extension_token ? ' · token set' : ' · approve on connect'}`
                                    : `${this.escapeHtml(p.browser)} · <code style="font-size:11px;">${this.escapeHtml(p.user_data_dir)}</code>`}${p.inherited ? ' · shared from another project' : (p.shared ? ' · shared on this host' : '')}${p.is_default ? ' · default' : ''}
                            </span>
                        </div>
                        ${p.inherited ? '' : `<div style="display:flex;gap:4px;flex-shrink:0;">
                            <button class="btn btn-sm btn-secondary" onclick="app.showBrowserProfileModal(${projectId}, ${p.id})" title="Edit browser profile">Edit</button>
                            <button class="btn btn-sm btn-danger" onclick="app.deleteBrowserProfile(${projectId}, ${p.id})" title="Delete browser profile">Del</button>
                        </div>`}
                    </div>
                `).join('') : '<div class="meta-empty">No browser profiles: sessions get the plain "playwright" server.</div>'}
                ${profiles.length ? `
                    <div style="display:flex;align-items:center;gap:6px;margin-top:8px;font-size:12px;">
                        <label for="bp-default-${projectId}">Default (served as "playwright"):</label>
                        <select id="bp-default-${projectId}" class="form-input" style="width:auto;" title="Default browser profile" onchange="app.setDefaultBrowserProfile(${projectId}, this.value)">
                            <option value="" ${defaultProfile ? '' : 'selected'}>none</option>
                            ${profiles.map(p => `<option value="${this.escapeHtml(p.name)}" ${p.name === defaultProfile ? 'selected' : ''}>${this.escapeHtml(p.name)}</option>`).join('')}
                        </select>
                    </div>` : ''}
                <button class="btn btn-sm btn-secondary" style="margin-top: 8px;" onclick="app.showBrowserProfileModal(${projectId})" title="Add browser profile">+ Add Browser Profile</button>
            `;
        } catch (e) {
            container.innerHTML = '<div class="meta-empty">Failed to load browser profiles.</div>';
        }
    }

    showBrowserProfileModal(projectId, profileId) {
        const p = profileId ? (this._browserProfiles || []).find(x => x.id === profileId) : null;
        const isEdit = !!p;
        const mode = p?.mode || 'dedicated';
        const browser = p?.browser || 'chrome';
        const content = `
            <form id="browser-profile-form" onsubmit="return false;">
                <div class="form-group">
                    <label class="form-label">Name</label>
                    <input type="text" class="form-input" name="name" value="${this.escapeHtml(p?.name || '')}" required placeholder="e.g. work" pattern="[a-z0-9][a-z0-9-]{0,39}">
                    <div style="font-size: 11px; color: var(--color-text-muted);">Lowercase letters, digits and dashes. The MCP server is playwright-&lt;name&gt;.</div>
                </div>
                <div class="form-group">
                    <label class="form-label">Mode</label>
                    <select class="form-input" name="mode" onchange="app.toggleBrowserProfileModeFields(this.value)">
                        <option value="dedicated" ${mode === 'dedicated' ? 'selected' : ''}>Dedicated browser (own data directory, no token)</option>
                        <option value="extension" ${mode === 'extension' ? 'selected' : ''}>Browser extension (user's running browser)</option>
                    </select>
                </div>
                <div class="form-group" data-bp-mode="dedicated">
                    <label class="form-label">Browser</label>
                    <select class="form-input" name="browser">
                        ${['chrome', 'msedge', 'chromium', 'firefox', 'webkit'].map(b => `<option value="${b}" ${b === browser ? 'selected' : ''}>${b}</option>`).join('')}
                    </select>
                </div>
                <div class="form-group" data-bp-mode="dedicated">
                    <label class="form-label">Browser data directory</label>
                    <input type="text" class="form-input" name="user_data_dir" value="${this.escapeHtml(p?.user_data_dir || '')}" placeholder="/home/dev/.cache/openpoet-browser/work">
                    <div style="font-size: 11px; color: var(--color-text-muted);">Absolute path on the session's host. Sign in to the account once in the browser this profile opens.</div>
                </div>
                <div class="form-group" data-bp-mode="extension">
                    <label class="form-label">Extension token</label>
                    <input type="password" class="form-input" name="extension_token" autocomplete="off" placeholder="${p?.has_extension_token ? 'Set — leave blank to keep it' : 'Optional — without it the extension asks to approve each connection'}">
                    ${p?.has_extension_token ? '<label style="font-size: 12px;"><input type="checkbox" name="clear_token"> Remove the stored token</label>' : ''}
                    <div style="font-size: 11px; color: var(--color-text-muted);">Stored encrypted and never shown again.</div>
                </div>
                <div class="form-group" data-bp-mode="extension">
                    <label class="form-label">Browser profile directory</label>
                    <input type="text" class="form-input" name="profile_dir_name" value="${this.escapeHtml(p?.profile_dir_name || '')}" placeholder="e.g. Profile 1">
                    <div style="font-size: 11px; color: var(--color-text-muted);">The profile of the user's browser that holds the extension (Default, Profile 1, ...). Blank: the last used profile with the extension.</div>
                </div>
                <div class="form-group">
                    <label style="font-size: 12px;"><input type="checkbox" name="shared" ${p?.shared ? 'checked' : ''}> Share with every project on this host</label>
                    <div style="font-size: 11px; color: var(--color-text-muted);">The browser and its extension belong to the machine: projects on the same SSH host and user (or all local projects) get this profile too.</div>
                </div>
            </form>
        `;
        const actions = `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button class="btn btn-primary" onclick="withLoading(this, () => app.saveBrowserProfile(${projectId}, ${profileId || 'null'}))">${isEdit ? 'Save' : 'Create'}</button>
        `;
        this.showModal(isEdit ? 'Edit Browser Profile' : 'New Browser Profile', content, actions);
        this.toggleBrowserProfileModeFields(mode);
    }

    toggleBrowserProfileModeFields(mode) {
        document.querySelectorAll('#browser-profile-form [data-bp-mode]').forEach(el => {
            el.style.display = el.dataset.bpMode === mode ? '' : 'none';
        });
    }

    async saveBrowserProfile(projectId, profileId) {
        const form = document.getElementById('browser-profile-form');
        const field = name => form.querySelector(`[name="${name}"]`);
        const data = {
            name: field('name').value.trim(),
            mode: field('mode').value,
            browser: field('browser').value,
            user_data_dir: field('user_data_dir').value.trim(),
            shared: field('shared').checked,
            profile_dir_name: field('profile_dir_name').value.trim()
        };
        const token = field('extension_token').value.trim();
        if (token) {
            data.extension_token = token;
        } else if (field('clear_token')?.checked) {
            data.extension_token = '';
        }
        try {
            if (profileId) {
                await this.api('PUT', `/projects/${projectId}/browser-profiles/${profileId}`, data);
            } else {
                await this.api('POST', `/projects/${projectId}/browser-profiles`, data);
            }
            this.hideModal();
            this.showToast('Success', profileId ? 'Browser profile updated' : 'Browser profile created', 'success');
            this.loadBrowserProfiles(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async toggleBrowserProfile(projectId, profileId, enabled) {
        try {
            await this.api('PUT', `/projects/${projectId}/browser-profiles/${profileId}`, { enabled });
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
        this.loadBrowserProfiles(projectId);
    }

    async setDefaultBrowserProfile(projectId, name) {
        try {
            await this.api('PUT', `/projects/${projectId}/browser-profiles/default`, { name });
            this.showToast('Success', name ? `Default browser profile: ${name}` : 'Default browser profile cleared', 'success');
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
        this.loadBrowserProfiles(projectId);
    }

    async deleteBrowserProfile(projectId, profileId) {
        const p = (this._browserProfiles || []).find(x => x.id === profileId);
        if (!confirm(`Delete browser profile "${p ? p.name : profileId}"? Its data directory is kept on the host.`)) return;
        try {
            await this.api('DELETE', `/projects/${projectId}/browser-profiles/${profileId}`);
            this.showToast('Success', 'Browser profile deleted', 'success');
            this.loadBrowserProfiles(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async showProjectMCPServerModal(projectId, mcpId) {
        let mcp = null;
        if (mcpId) {
            const data = await this.api('GET', `/projects/${projectId}/mcp-servers`);
            mcp = (data.project_mcp_servers || []).find(m => m.id === mcpId);
        }

        const isEdit = !!mcp;
        const title = isEdit ? 'Edit Project MCP Server' : 'New Project MCP Server';

        const content = `
            <form id="project-mcp-form">
                <div class="form-group">
                    <label class="form-label">Name</label>
                    <input type="text" class="form-input" name="name" value="${this.escapeHtml(mcp?.name || '')}" required placeholder="e.g. my-mcp-server">
                </div>
                <div class="form-group">
                    <label class="form-label">Command</label>
                    <input type="text" class="form-input" name="command" value="${this.escapeHtml(mcp?.command || '')}" required placeholder="e.g. npx @modelcontextprotocol/server">
                </div>
                <div class="form-group">
                    <label class="form-label">Arguments (JSON array)</label>
                    <input type="text" class="form-input" name="args" value="${this.escapeHtml(mcp?.args || '[]')}">
                </div>
                <div class="form-group">
                    <label class="form-label">Environment (JSON object)</label>
                    <input type="text" class="form-input" name="env" value="${this.escapeHtml(mcp?.env || '{}')}">
                </div>
            </form>
        `;

        const actions = `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button class="btn btn-primary" onclick="withLoading(this, () => app.saveProjectMCPServer(${projectId}, ${mcpId || 'null'}))">${isEdit ? 'Save' : 'Create'}</button>
        `;

        this.showModal(title, content, actions);
    }

    async saveProjectMCPServer(projectId, mcpId) {
        const form = document.getElementById('project-mcp-form');
        const data = {
            name: form.querySelector('input[name="name"]').value.trim(),
            command: form.querySelector('input[name="command"]').value.trim(),
            args: form.querySelector('input[name="args"]').value || '[]',
            env: form.querySelector('input[name="env"]').value || '{}'
        };

        if (!data.name || !data.command) {
            this.showToast('Error', 'Name and command are required', 'error');
            return;
        }

        try {
            if (mcpId) {
                await this.api('PUT', `/projects/${projectId}/mcp-servers/${mcpId}`, data);
            } else {
                await this.api('POST', `/projects/${projectId}/mcp-servers`, data);
            }
            this.hideModal();
            this.showToast('Success', mcpId ? 'MCP server updated' : 'MCP server created', 'success');
            this.loadProjectMCPServers(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async toggleProjectMCPServer(projectId, mcpId, enabled) {
        try {
            await this.api('PUT', `/projects/${projectId}/mcp-servers/${mcpId}`, { enabled });
        } catch (e) {
            this.showToast('Error', e.message, 'error');
            this.loadProjectMCPServers(projectId);
        }
    }

    async deleteProjectMCPServer(projectId, mcpId, name) {
        if (!confirm(`Delete project MCP server "${name}"?`)) return;
        try {
            await this.api('DELETE', `/projects/${projectId}/mcp-servers/${mcpId}`);
            this.showToast('Success', 'MCP server deleted', 'success');
            this.loadProjectMCPServers(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    // --- End Project MCP Servers ---

    // --- Project Shares ---

    async loadProjectShares(projectId) {
        const container = document.getElementById('project-shares-list');
        const summaryEl = document.getElementById('project-shares-summary');
        if (!container) return;

        try {
            const shares = await this.api('GET', `/projects/${projectId}/shares`);

            if (summaryEl) {
                summaryEl.textContent = shares.length ? `${shares.length} project(s)` : 'None';
            }

            if (shares.length === 0) {
                container.innerHTML = `
                    <div class="meta-empty">No shared projects. Sessions can't read files from other projects.</div>
                    <button class="btn btn-sm btn-secondary" style="margin-top: 8px;"
                        onclick="app.showSharesModal(${projectId})" title="Configure shared file access">Configure Shared Access</button>
                `;
            } else {
                const tags = shares.map(s =>
                    `<span class="badge badge-outline" style="margin: 2px 4px;" title="${this.escapeHtml(s.path)}">${this.escapeHtml(s.name)}</span>`
                ).join('');
                container.innerHTML = `
                    <div style="display: flex; flex-wrap: wrap; gap: 4px; margin-bottom: 8px;">${tags}</div>
                    <button class="btn btn-sm btn-secondary" onclick="app.showSharesModal(${projectId})" title="Configure shared file access">Configure</button>
                `;
            }
        } catch (e) {
            container.innerHTML = '<div class="meta-empty">Failed to load shared projects.</div>';
        }
    }

    async showSharesModal(projectId) {
        const shares = await this.api('GET', `/projects/${projectId}/shares`);
        const sharedIds = new Set(shares.map(s => s.project_id));
        const otherProjects = this.projects.filter(p => p.id !== projectId);

        if (otherProjects.length === 0) {
            this.showToast('Info', 'No other projects available to share with.', 'info');
            return;
        }

        const content = `
            <p style="font-size: 12px; color: var(--color-text-muted); margin-bottom: 12px;">
                Select projects whose files this project's sessions can read.
            </p>
            <div class="project-tools-grid">
                ${otherProjects.map(p => {
                    const checked = sharedIds.has(p.id) ? 'checked' : '';
                    return `<label class="tp-tool-item" title="${this.escapeHtml(p.path)}">
                        <input type="checkbox" data-share-project-id="${p.id}" ${checked}>
                        <span class="tp-tool-name">${this.escapeHtml(p.name)}</span>
                        <span class="tp-tool-desc">${this.escapeHtml(p.type)}</span>
                    </label>`;
                }).join('')}
            </div>
        `;

        const actions = `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button class="btn btn-primary" onclick="withLoading(this, () => app.saveProjectShares(${projectId}))">Save</button>
        `;

        this.showModal('Shared File Access', content, actions);
    }

    async saveProjectShares(projectId) {
        const checkboxes = document.querySelectorAll('#modal-container input[data-share-project-id]');
        const sharedIds = Array.from(checkboxes)
            .filter(cb => cb.checked)
            .map(cb => parseInt(cb.dataset.shareProjectId));

        try {
            await this.api('PUT', `/projects/${projectId}/shares`, { shared_project_ids: sharedIds });
            this.hideModal();
            this.showToast('Success', 'Shared access updated', 'success');
            this.loadProjectShares(projectId);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    // --- End Project Shares ---

    async loadProjectTokenUsage(projectId, days = 30) {
        const container = document.getElementById('project-token-usage');
        if (!container) return;

        // Update period selector active state
        document.querySelectorAll('.token-usage-period-btn').forEach(btn => {
            btn.classList.toggle('active', parseInt(btn.dataset.days) === days);
        });

        try {
            const data = await this.api('GET', `/token-usage/summary?project_id=${projectId}&days=${days}`);
            const s = data.summary;

            if (!s || (s.total_requests === 0)) {
                container.innerHTML = '<div class="meta-empty">No token usage data for this period.</div>';
                return;
            }

            const totalTokens = (s.total_input_tokens || 0) + (s.total_output_tokens || 0);

            let html = `
                <div class="token-usage-grid">
                    <div class="token-usage-stat">
                        <div class="label">Total Tokens</div>
                        <div class="value">${totalTokens.toLocaleString()}</div>
                    </div>
                    <div class="token-usage-stat">
                        <div class="label">Estimated Cost</div>
                        <div class="value cost">$${(s.total_cost_usd || 0).toFixed(4)}</div>
                    </div>
                    <div class="token-usage-stat">
                        <div class="label">Input Tokens</div>
                        <div class="value">${(s.total_input_tokens || 0).toLocaleString()}</div>
                    </div>
                    <div class="token-usage-stat">
                        <div class="label">Output Tokens</div>
                        <div class="value">${(s.total_output_tokens || 0).toLocaleString()}</div>
                    </div>
                </div>`;

            // By Model table
            if (data.by_model && data.by_model.length > 0) {
                html += `<div class="token-usage-table-wrap"><table class="token-usage-model-table">
                    <thead><tr><th>Model</th><th>Input</th><th>Output</th><th>Cost</th><th>Reqs</th></tr></thead>
                    <tbody>`;
                for (const m of data.by_model) {
                    const shortModel = (m.model || 'unknown').replace(/^claude-/, '').replace(/-\d{8}$/, '');
                    html += `<tr>
                        <td>${this.escapeHtml(shortModel)}</td>
                        <td>${(m.total_input_tokens || 0).toLocaleString()}</td>
                        <td>${(m.total_output_tokens || 0).toLocaleString()}</td>
                        <td>$${(m.total_cost_usd || 0).toFixed(4)}</td>
                        <td>${m.total_requests || 0}</td>
                    </tr>`;
                }
                html += '</tbody></table></div>';
            }

            // Daily bars (last N days)
            if (data.daily && data.daily.length > 0) {
                const maxTokens = Math.max(...data.daily.map(d => (d.total_input_tokens || 0) + (d.total_output_tokens || 0)));
                html += '<div style="margin-top:12px">';
                for (const d of data.daily.slice(0, 7)) {
                    const dayTokens = (d.total_input_tokens || 0) + (d.total_output_tokens || 0);
                    const pct = maxTokens > 0 ? (dayTokens / maxTokens * 100) : 0;
                    const shortDate = d.date ? d.date.slice(5) : '?';
                    html += `<div class="token-usage-bar-row">
                        <span class="bar-label">${shortDate}</span>
                        <div class="bar-track"><div class="bar-fill" style="width:${pct}%"></div></div>
                        <span class="bar-value">${dayTokens.toLocaleString()}</span>
                    </div>`;
                }
                html += '</div>';
            }

            container.innerHTML = html;
        } catch (e) {
            container.innerHTML = '<div class="meta-empty">Failed to load token usage data.</div>';
        }
    }

    async loadGlobalTokenUsage(days = 30) {
        const container = document.getElementById('token-usage-global-content');
        if (!container) return;

        container.innerHTML = '<div class="meta-empty">Loading...</div>';

        try {
            const data = await this.api('GET', `/token-usage/summary?days=${days}`);
            const s = data.summary;

            if (!s || s.total_requests === 0) {
                container.innerHTML = `
                    <div class="token-usage-period-selector" style="padding:0 16px;margin-top:12px">
                        <button class="token-usage-period-btn${days===7?' active':''}" onclick="app.loadGlobalTokenUsage(7)">7d</button>
                        <button class="token-usage-period-btn${days===30?' active':''}" onclick="app.loadGlobalTokenUsage(30)">30d</button>
                        <button class="token-usage-period-btn${days===90?' active':''}" onclick="app.loadGlobalTokenUsage(90)">90d</button>
                    </div>
                    <div class="meta-empty">No token usage data for this period.</div>`;
                return;
            }

            const totalTokens = (s.total_input_tokens || 0) + (s.total_output_tokens || 0);

            let html = `<div style="padding:0 16px">
                <div class="token-usage-period-selector" style="margin-top:12px">
                    <button class="token-usage-period-btn${days===7?' active':''}" onclick="app.loadGlobalTokenUsage(7)">7d</button>
                    <button class="token-usage-period-btn${days===30?' active':''}" onclick="app.loadGlobalTokenUsage(30)">30d</button>
                    <button class="token-usage-period-btn${days===90?' active':''}" onclick="app.loadGlobalTokenUsage(90)">90d</button>
                </div>

                <div class="token-usage-grid">
                    <div class="token-usage-stat">
                        <div class="label">Total Tokens</div>
                        <div class="value">${totalTokens.toLocaleString()}</div>
                    </div>
                    <div class="token-usage-stat">
                        <div class="label">Estimated Cost</div>
                        <div class="value cost">$${(s.total_cost_usd || 0).toFixed(4)}</div>
                    </div>
                    <div class="token-usage-stat">
                        <div class="label">Input Tokens</div>
                        <div class="value">${(s.total_input_tokens || 0).toLocaleString()}</div>
                    </div>
                    <div class="token-usage-stat">
                        <div class="label">Output Tokens</div>
                        <div class="value">${(s.total_output_tokens || 0).toLocaleString()}</div>
                    </div>
                </div>`;

            // By Model (one row per model, aggregated across all sources)
            if (data.by_model && data.by_model.length > 0) {
                html += '<h3 style="font-size:14px;margin:16px 0 8px;color:var(--color-text-secondary)">By Model</h3>';
                html += `<div class="token-usage-table-wrap"><table class="token-usage-model-table">
                    <thead><tr><th>Model</th><th>Input</th><th>Output</th><th>Cost</th><th>Reqs</th></tr></thead>
                    <tbody>`;
                for (const m of data.by_model) {
                    const shortModel = (m.model || 'unknown').replace(/^claude-/, '').replace(/-\d{8}$/, '');
                    html += `<tr>
                        <td>${this.escapeHtml(shortModel)}</td>
                        <td>${(m.total_input_tokens || 0).toLocaleString()}</td>
                        <td>${(m.total_output_tokens || 0).toLocaleString()}</td>
                        <td>$${(m.total_cost_usd || 0).toFixed(4)}</td>
                        <td>${m.total_requests || 0}</td>
                    </tr>`;
                }
                html += '</tbody></table></div>';
            }

            // AI Assistant section
            if (data.by_ai_subcategory && data.by_ai_subcategory.length > 0) {
                const subcatLabels = {
                    'chat': 'Chat',
                    'skill_generate': 'Generate Skill',
                    'skill_validate': 'Validate Skill',
                    'meta_eval': 'Evaluate Goal (legacy)',
                    'session_eval': 'Evaluate Session',
                    '': 'Other',
                };
                // Calculate AI totals
                let aiInput = 0, aiOutput = 0, aiCost = 0, aiReqs = 0;
                for (const s of data.by_ai_subcategory) {
                    aiInput += s.total_input_tokens || 0;
                    aiOutput += s.total_output_tokens || 0;
                    aiCost += s.total_cost_usd || 0;
                    aiReqs += s.total_requests || 0;
                }
                html += `<h3 style="font-size:14px;margin:16px 0 8px;color:var(--color-text-secondary)">AI Assistant</h3>`;
                html += `<div class="token-project-card">
                    <div class="token-project-header">
                        <span class="token-project-name">AI Assistant</span>
                        <span class="token-project-cost">$${aiCost.toFixed(4)}</span>
                    </div>
                    <div class="token-project-stats">
                        <span>${(aiInput + aiOutput).toLocaleString()} tokens</span>
                        <span>${aiReqs} reqs</span>
                        <span>In: ${aiInput.toLocaleString()}</span>
                        <span>Out: ${aiOutput.toLocaleString()}</span>
                    </div>`;
                html += `<div class="token-usage-table-wrap"><table class="token-usage-model-table token-project-model-table">
                    <thead><tr><th>Type</th><th>Model</th><th>Input</th><th>Output</th><th>Cost</th><th>Reqs</th></tr></thead>
                    <tbody>`;
                for (const s of data.by_ai_subcategory) {
                    const shortModel = (s.model || 'unknown').replace(/^claude-/, '').replace(/-\d{8}$/, '');
                    const label = subcatLabels[s.subcategory] || s.subcategory || 'Other';
                    html += `<tr>
                        <td>${this.escapeHtml(label)}</td>
                        <td>${this.escapeHtml(shortModel)}</td>
                        <td>${(s.total_input_tokens || 0).toLocaleString()}</td>
                        <td>${(s.total_output_tokens || 0).toLocaleString()}</td>
                        <td>$${(s.total_cost_usd || 0).toFixed(4)}</td>
                        <td>${s.total_requests || 0}</td>
                    </tr>`;
                }
                html += '</tbody></table></div></div>';
            }

            // By Project (with inline model breakdown)
            if (data.by_project && data.by_project.length > 0) {
                const projectModels = {};
                if (data.by_project_model) {
                    for (const pm of data.by_project_model) {
                        if (!projectModels[pm.project_id]) projectModels[pm.project_id] = [];
                        projectModels[pm.project_id].push(pm);
                    }
                }

                html += '<h3 style="font-size:14px;margin:16px 0 8px;color:var(--color-text-secondary)">By Project</h3>';

                for (const p of data.by_project) {
                    const totalTokens = (p.total_input_tokens || 0) + (p.total_output_tokens || 0);
                    html += `<div class="token-project-card">
                        <div class="token-project-header">
                            <span class="token-project-name">${this.escapeHtml(p.project_name)}</span>
                            <span class="token-project-cost">$${(p.total_cost_usd || 0).toFixed(4)}</span>
                        </div>
                        <div class="token-project-stats">
                            <span>${totalTokens.toLocaleString()} tokens</span>
                            <span>${(p.total_requests || 0)} reqs</span>
                            <span>In: ${(p.total_input_tokens || 0).toLocaleString()}</span>
                            <span>Out: ${(p.total_output_tokens || 0).toLocaleString()}</span>
                        </div>`;

                    const models = projectModels[p.project_id];
                    if (models && models.length > 0) {
                        html += `<div class="token-usage-table-wrap"><table class="token-usage-model-table token-project-model-table">
                            <thead><tr><th>Model</th><th>Input</th><th>Output</th><th>Cost</th><th>Reqs</th></tr></thead>
                            <tbody>`;
                        for (const m of models) {
                            const shortModel = (m.model || 'unknown').replace(/^claude-/, '').replace(/-\d{8}$/, '');
                            html += `<tr>
                                <td>${this.escapeHtml(shortModel)}</td>
                                <td>${(m.total_input_tokens || 0).toLocaleString()}</td>
                                <td>${(m.total_output_tokens || 0).toLocaleString()}</td>
                                <td>$${(m.total_cost_usd || 0).toFixed(4)}</td>
                                <td>${m.total_requests || 0}</td>
                            </tr>`;
                        }
                        html += '</tbody></table></div>';
                    }

                    html += '</div>';
                }
            }

            // Daily bars
            if (data.daily && data.daily.length > 0) {
                html += '<h3 style="font-size:14px;margin:16px 0 8px;color:var(--color-text-secondary)">Daily Usage</h3>';
                const maxTokens = Math.max(...data.daily.map(d => (d.total_input_tokens || 0) + (d.total_output_tokens || 0)));
                for (const d of data.daily.slice(0, 14)) {
                    const dayTokens = (d.total_input_tokens || 0) + (d.total_output_tokens || 0);
                    const pct = maxTokens > 0 ? (dayTokens / maxTokens * 100) : 0;
                    const shortDate = d.date ? d.date.slice(5) : '?';
                    html += `<div class="token-usage-bar-row">
                        <span class="bar-label">${shortDate}</span>
                        <div class="bar-track"><div class="bar-fill" style="width:${pct}%"></div></div>
                        <span class="bar-value">${dayTokens.toLocaleString()}</span>
                    </div>`;
                }
            }

            html += '</div>';
            container.innerHTML = html;
        } catch (e) {
            container.innerHTML = '<div class="meta-empty">Failed to load token usage data.</div>';
        }
    }

    clearTokenUsage() {
        showConfirmModal(
            'Clear token data?',
            'All token usage records will be permanently removed. This action cannot be undone.',
            async () => {
                try {
                    const result = await this.api('DELETE', '/token-usage');
                    this.showToast(`${result.deleted} records removed`, 'success');
                    this.loadGlobalTokenUsage(30);
                } catch (e) {
                    this.showToast('Error clearing data: ' + e.message, 'error');
                }
            },
            'Clear'
        );
    }

    async editMemoryDocWithAI(projectId) {
        const project = this.projects.find(p => p.id === projectId) || this._detailProject;
        if (!project || !window.aiChat) return;
        try {
            const result = await this.api('POST', '/ai/initiate-memory-doc-edit', { project_id: projectId });
            if (result?.conversation_id) {
                window.aiChat.open();
                window.aiChat.loadConversation(result.conversation_id);
            }
        } catch (e) {
            this.showToast('Error starting memory doc editing', 'error');
        }
    }

    duplicateProject(projectId) {
        const project = this.projects.find(p => p.id === projectId) || this._detailProject;
        if (!project) return;

        const defaultName = project.name + ' (Copy)';

        let content = `
            <form id="duplicate-project-form">
                <div class="form-group">
                    <label class="form-label">Name</label>
                    <input type="text" class="form-input" name="name" value="${this.escapeHtml(defaultName)}" required>
                </div>
                <div class="form-group">
                    <label class="form-label">Path</label>
                    <input type="text" class="form-input" name="path" value="${this.escapeHtml(project.path)}" required>
                </div>
                <div class="form-group">
                    <label class="form-label">Type</label>
                    <select class="form-select" name="type" onchange="app.toggleSSHFields(this.value)">
                        <option value="local" ${project.type === 'local' ? 'selected' : ''}>Local</option>
                        <option value="remote" ${project.type === 'remote' ? 'selected' : ''}>Remote (SSH)</option>
                    </select>
                </div>
                <div id="ssh-fields" class="${project.type !== 'remote' ? 'hidden' : ''}">
                    <div class="form-group">
                        <label class="form-label">SSH Host</label>
                        <input type="text" class="form-input" name="ssh_host" value="${this.escapeHtml(project.ssh_host?.String || '')}">
                    </div>
                    <div class="form-group">
                        <label class="form-label">SSH Port</label>
                        <input type="number" class="form-input" name="ssh_port" value="${project.ssh_port?.Int64 || 22}">
                    </div>
                    <div class="form-group">
                        <label class="form-label">SSH User</label>
                        <input type="text" class="form-input" name="ssh_user" value="${this.escapeHtml(project.ssh_user?.String || '')}">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Auth Type</label>
                        <select class="form-select" name="ssh_auth_type" onchange="app.toggleSSHCredentialField(this.value)">
                            <option value="default_keys" ${!project.ssh_auth_type?.String || project.ssh_auth_type?.String === 'default_keys' ? 'selected' : ''}>Default SSH Keys (~/.ssh/)</option>
                            <option value="password" ${project.ssh_auth_type?.String === 'password' ? 'selected' : ''}>Password</option>
                            <option value="key" ${project.ssh_auth_type?.String === 'key' ? 'selected' : ''}>Private Key</option>
                        </select>
                    </div>
                    <div class="form-group ${!project.ssh_auth_type?.String || project.ssh_auth_type?.String === 'default_keys' ? 'hidden' : ''}" id="ssh-credential-group">
                        <label class="form-label">Credential (Password or Key)</label>
                        <textarea class="form-textarea" name="ssh_credential" placeholder="Leave empty to keep the same credential from the original project"></textarea>
                    </div>
                </div>
            </form>
        `;

        const actions = `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button class="btn btn-primary" onclick="app.executeDuplicate(${project.id})">Duplicate</button>
        `;

        this.showModal('Duplicate Project', content, actions);
    }

    async executeDuplicate(projectId) {
        const form = document.getElementById('duplicate-project-form');
        const formData = new FormData(form);
        const data = {
            name: formData.get('name'),
            path: formData.get('path'),
            type: formData.get('type'),
            ssh_host: formData.get('ssh_host') || '',
            ssh_port: parseInt(formData.get('ssh_port')) || 0,
            ssh_user: formData.get('ssh_user') || '',
            ssh_auth_type: formData.get('ssh_auth_type') || '',
            ssh_credential: formData.get('ssh_credential') || ''
        };

        try {
            await this.api('POST', `/projects/${projectId}/duplicate`, data);
            this.hideModal();
            this.showToast('Success', 'Project duplicated', 'success');
            this.loadProjects();
            this.showView('projects');
        } catch (error) {
            this._showApiError(error);
        }
    }

    // Sessions
    async loadSessions() {
        // Re-entrancy guard: if a loadSessions call is already in flight,
        // wait for it to finish instead of firing a concurrent one.
        // This prevents interleaved syncSessionTabs calls from corrupting tab state.
        if (this._loadSessionsPromise) {
            return this._loadSessionsPromise;
        }
        this._loadSessionsPromise = this._doLoadSessions();
        try {
            return await this._loadSessionsPromise;
        } finally {
            this._loadSessionsPromise = null;
        }
    }

    async _doLoadSessions() {
        try {
            const [sessions, activeDetails] = await Promise.all([
                this.api('GET', '/sessions?view=summary'),
                this.api('GET', '/sessions/active-details')
            ]);
            this.activeSessionDetails = activeDetails || [];
            const activeById = new Map(this.activeSessionDetails.map(s => [s.id, s]));
            this.sessions = sessions.map(s => {
                const active = activeById.get(s.id);
                return active ? { ...s, ...active } : s;
            });
            this.renderSessions();
            this._restoreScrollTop('sessions-list', this._viewState['sessions']?.scrollTop);
        } catch (error) {
            this._showApiError(error);
        }
    }

    renderSessions() {
        const container = document.getElementById('sessions-list');
        if (!container) return;

        const activeSessions = this.activeSessionDetails || [];

        // Sync tab sidebar (uses full sessions list)
        const activeFromSessions = this.sessions.filter(s => s.status === 'running' || s.status === 'starting');
        this.syncSessionTabs(activeFromSessions);

        if (activeSessions.length === 0) {
            container.innerHTML = `
                <div class="empty-state">
                    <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                        <polyline points="4 17 10 11 4 5"></polyline>
                        <line x1="12" y1="19" x2="20" y2="19"></line>
                    </svg>
                    <h3>No active sessions</h3>
                    <p>Click "New Session" to start one</p>
                </div>
            `;
            return;
        }

        // Group sessions by project_id
        const projectGroups = {};
        for (const session of activeSessions) {
            const pid = session.project_id;
            if (!projectGroups[pid]) projectGroups[pid] = [];
            projectGroups[pid].push(session);
        }

        // Sort groups alphabetically by project name
        const sortedPids = Object.keys(projectGroups).sort((a, b) => {
            const nameA = (projectGroups[a][0].project_name || '').toLowerCase();
            const nameB = (projectGroups[b][0].project_name || '').toLowerCase();
            return nameA.localeCompare(nameB);
        });

        let html = '';
        for (const pid of sortedPids) {
            const sessions = projectGroups[pid];
            const firstSession = sessions[0];
            const projectName = firstSession.project_name || `Project #${pid}`;
            const hostLabel = firstSession.project_type === 'remote' && firstSession.project_ssh_host
                ? ` @ ${this.escapeHtml(firstSession.project_ssh_host)}` : '';
            const projectId = parseInt(pid);
            const isCollapsed = this._collapsedProjectGroups.has(projectId);
            const sessionCount = sessions.length;

            html += `
            <div class="project-group" data-project-id="${pid}">
                <div class="project-group-header" onclick="app.toggleProjectGroup(${pid})">
                    <svg class="project-group-chevron${isCollapsed ? ' collapsed' : ''}" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="6 9 12 15 18 9"/></svg>
                    <span class="project-group-name">${this.escapeHtml(projectName)}${hostLabel}</span>
                    <span class="project-group-count">${sessionCount}</span>
                </div>
                <div class="project-group-body${isCollapsed ? ' collapsed' : ''}">`;

            for (const session of sessions) {
                html += this._renderSessionCard(session);
            }

            html += `</div></div>`;
        }

        container.innerHTML = html;

        // Attach tooltip to truncated session names
        container.querySelectorAll('.session-card-name').forEach(nameEl => {
            this._attachSessionNameTooltip(nameEl, nameEl.textContent);
        });
    }

    _renderSessionCard(session) {
        const displayName = session.name || session.project_name || 'Unknown';
        const elapsed = this.formatElapsed(session.start_time);
        const totalTokens = (session.total_input_tokens || 0) + (session.total_output_tokens || 0);
        const tokenLabel = totalTokens > 0 ? this.formatTokens(totalTokens) : '--';
        const costLabel = session.total_cost > 0 ? `$${session.total_cost.toFixed(3)}` : '';
        const lastActivity = session.last_activity_at?.Valid
            ? this.formatTimeAgo(session.last_activity_at.Time) : '';
        const taskLabel = session.task_title
            ? `<span class="session-card-task" title="${this.escapeHtml(session.task_title)}">${this.escapeHtml(this.truncateStr(session.task_title, 40))}</span>`
            : '';
        const pendingBadge = session.has_pending_permission
            ? '<span class="badge badge-pending-perm" title="Awaiting input">!</span>' : '';
        const mode = session.execution_mode || 'idle';
        const modeLabels = { plan_mode: 'Plan', executing: 'Exec', idle: 'Idle' };
        const modeLabel = modeLabels[mode] || mode;

        const isCopilot = session.backend === 'copilot';
        const isACP = session.backend === 'acp';
        const isCodex = session.backend === 'codex';
        const isOpenCode = session.backend === 'opencode';
        const isAntigravity = session.backend === 'antigravity';
        const backendBadge = isCopilot ? '<span class="badge badge-copilot" style="margin-left:4px;">Copilot</span>'
            : isACP ? '<span class="badge badge-acp" style="margin-left:4px;">ACP</span>'
            : isCodex ? '<span class="badge badge-codex" style="margin-left:4px;">Codex</span>'
            : isOpenCode ? '<span class="badge badge-opencode" style="margin-left:4px;">OpenCode</span>'
            : isAntigravity ? '<span class="badge badge-antigravity" style="margin-left:4px;">Antigravity</span>' : '';

        return `
            <div class="session-card" onclick="app.openTerminal('${session.id}')">
                <div class="session-card-header">
                    <span class="badge badge-mode-${this.escapeHtml(mode)}" data-session-mode="${session.id}">${this.escapeHtml(modeLabel)}</span>
                    ${backendBadge}
                    ${pendingBadge}
                    <span class="session-card-name">${this.escapeHtml(displayName)}</span>
                    <button class="btn btn-danger btn-sm session-card-stop" onclick="event.stopPropagation(); app.stopSession('${session.id}')">
                        Stop
                    </button>
                </div>
                <div class="session-card-meta">
                    ${taskLabel}
                </div>
                <div class="session-card-stats">
                    <span class="session-card-stat" title="Elapsed time">
                        <svg viewBox="0 0 24 24" width="12" height="12" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="10"/><polyline points="12 6 12 12 16 14"/></svg>
                        <span class="session-elapsed" data-start="${session.start_time}">${elapsed}</span>
                    </span>
                    ${!isCopilot && !isACP && !isCodex ? `<span class="session-card-stat" title="Tokens used">
                        <svg viewBox="0 0 24 24" width="12" height="12" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 2L2 7l10 5 10-5-10-5z"/><path d="M2 17l10 5 10-5"/><path d="M2 12l10 5 10-5"/></svg>
                        ${tokenLabel}${costLabel ? ` (${costLabel})` : ''}
                    </span>` : ''}
                    ${isACP ? this.renderACPUsageStat(session) : ''}
                    ${this._sessionRuntimeSettingsStat(session)}
                    ${lastActivity ? `<span class="session-card-stat" title="Last activity">${lastActivity}</span>` : ''}
                </div>
            </div>
        `;
    }

    // Model · effort the session runs: what the runtime reported, else the
    // explicit value it was started with. Never "default": a session from
    // before explicit settings shows "?" until the runtime reports it.
    _sessionRuntimeSettingsStat(session) {
        const explicit = v => !!v && !['default', 'reset'].includes(String(v).toLowerCase());
        const reportedModel = session.model && session.model !== 'unknown' ? session.model : '';
        const configuredModel = session.requested_model || (session.backend !== 'claude_code' ? reportedModel : '');
        const reportedEffort = session.effective_effort || '';
        const configuredEffort = session.effort || '';
        if (!reportedModel && !configuredModel && !reportedEffort && !configuredEffort) return '';
        const model = reportedModel || (explicit(configuredModel) ? configuredModel : '?');
        const effort = reportedEffort || (explicit(configuredEffort) ? configuredEffort : (configuredEffort ? '?' : ''));
        const describe = (label, reported, configured, source) => {
            const origin = configured ? `configured ${configured}${source ? ` from ${source}` : ''}` : 'not configured';
            return `${label}: ${reported || configured || '?'} — ${reported ? 'reported by the runtime' : 'not yet reported by the runtime'}; ${origin}`;
        };
        const sameModel = (c, r) => {
            const n = v => String(v).toLowerCase().replace(/\[1m\]$/, '');
            const cc = n(c), rr = n(r);
            return cc === rr || (['opus', 'sonnet', 'haiku', 'fable'].includes(cc) && rr.startsWith(`claude-${cc}-`)) || (['best', 'opusplan'].includes(cc) && rr.startsWith('claude-'));
        };
        const warnings = [];
        if (!explicit(configuredModel) && configuredModel) warnings.push('Session started before explicit settings (account default)');
        else if (reportedModel && configuredModel && !sameModel(configuredModel, reportedModel)) warnings.push(`Runtime runs ${reportedModel}, configured ${configuredModel}`);
        if (reportedEffort && explicit(configuredEffort) && reportedEffort !== configuredEffort) warnings.push(`Runtime runs effort ${reportedEffort}, configured ${configuredEffort}`);
        const title = [
            describe('Model', reportedModel, configuredModel, session.model_source),
            describe('Effort', reportedEffort, configuredEffort, session.effort_source),
            ...warnings.map(w => `⚠ ${w}`),
        ].join('\n');
        const shortModel = model.replace(/^claude-/, '');
        return `<span class="session-card-stat${warnings.length ? ' session-card-stat-warn' : ''}" title="${this.escapeHtml(title)}">
                        ${warnings.length ? '⚠ ' : ''}${this.escapeHtml(shortModel)}${effort ? ` · ${this.escapeHtml(effort)}` : ''}
                    </span>`;
    }

    async openTerminal(sessionId, sessionData = null, customName = null, options = {}) {
        console.log('openTerminal called with:', sessionId);
        if (options.updateURL !== false) this._abandonPendingLink();

        // Set pending session flag to prevent race conditions with restoreTabsFromStorage
        this.pendingSessionOpen = { sessionId, timestamp: Date.now() };

        // Dismiss any active tooltip/popup before switching views
        this._hideSessionTooltip();
        this._hideSessionPopup();

        // Find session data (use provided data or look it up)
        let session = sessionData || this.sessions.find(s => s.id === sessionId);
        if (!session) {
            console.error('Session not found:', sessionId);
            this.pendingSessionOpen = null;
            return;
        }

        // Add to sessions array if not already there
        if (!this.sessions.find(s => s.id === sessionId)) {
            this.sessions.push(session);
        }

        // Show terminal view if not already visible
        this.showTerminalView({ updateURL: false });

        // Refresh sessions to sync tabs: that refresh is what creates a missing
        // tab. A session that already has its tab skips it, since the list
        // carries the whole session history and is the slowest call here.
        if (!this.openTabs.has(sessionId) || !document.querySelector(`.terminal-tab[data-session-id="${sessionId}"]`)) {
            await this.loadSessions();
        }

        // If custom name provided, update it
        if (customName) {
            const tabData = this.openTabs.get(sessionId);
            if (tabData) {
                tabData.sessionName = customName;
                // Update tab name in UI (preserve task subtitle)
                const tab = document.querySelector(`.terminal-tab[data-session-id="${sessionId}"]`);
                if (tab) {
                    const nameContainer = tab.querySelector('.terminal-tab-name');
                    if (nameContainer) {
                        const nameText = nameContainer.querySelector('.terminal-tab-name-text');
                        if (nameText) {
                            nameText.textContent = customName;
                        } else {
                            nameContainer.textContent = customName;
                        }
                        // Update tooltip with full task title or custom name
                        const taskSpan = nameContainer.querySelector('.terminal-tab-task');
                        nameContainer.dataset.fullName = taskSpan ? taskSpan.textContent : customName;
                    }
                }
            }
        }

        // Connect terminal for this session
        const tabData = this.openTabs.get(sessionId);
        if (tabData) {
            const tabName = tabData.sessionName;
            window.terminalManager.connect(sessionId, tabName, session);
            tabData.connected = true;
        }

        // Update active tab UI
        this.updateTabActiveState(sessionId, { updateURL: false });
        this.currentSession = sessionId;

        // Update tools badge for this session
        this._updateSessionToolsBadge(sessionId);
        this._updateLinkTaskButton(sessionId);

        // Close tools panel when switching sessions
        const toolsPanel = document.getElementById('session-tools-panel');
        if (toolsPanel) toolsPanel.style.display = 'none';

        // Save tabs to storage
        this.saveTabsToStorage();

        // Clear pending session flag and ensure this session remains active
        this.pendingSessionOpen = null;

        // Check if the session tab still exists (it may have been removed by
        // syncSessionTabs if the session died immediately after creation)
        if (!this.openTabs.has(sessionId)) {
            console.error(`[openTerminal] Session ${sessionId} died before terminal could connect`);
            this.showToast('Session ended unexpectedly. Check server logs for details.', 'error');
            // Navigate back to sessions view
            this.showView('sessions');
            return;
        }

        // Double-check that the requested session is actually active
        // (protect against race conditions from restoreTabsFromStorage)
        if (window.terminalManager.activeSessionId !== sessionId) {
            console.warn(`[openTerminal] Active session mismatch! Requested: ${sessionId}, Active: ${window.terminalManager.activeSessionId}. Forcing switch...`);
            window.terminalManager.switchToSession(sessionId);
            this.currentSession = sessionId;
            this.updateTabActiveState(sessionId, { updateURL: false });
        }

        if (options.updateURL !== false) {
            this._syncURLState();
        }
    }

    async stopSession(sessionId) {
        console.log('stopSession called with:', sessionId);

        const doStop = async () => {
            try {
                await this.api('DELETE', `/sessions/${sessionId}`);
                this.showToast('Success', 'Session stopped', 'success');

                // Remove tab
                const tabElement = document.querySelector(`.terminal-tab[data-session-id="${sessionId}"]`);
                if (tabElement) tabElement.remove();
                this.openTabs.delete(sessionId);
                window.terminalManager.disconnect(sessionId);
                this.saveTabsToStorage();

                // Switch to next active session if available, otherwise show empty state
                if (this.openTabs.size > 0) {
                    const nextSessionId = Array.from(this.openTabs.keys())[0];
                    this.openTerminal(nextSessionId);
                } else {
                    this._showSessionsEmptyState();
                }

                await this.loadSessions();
            } catch (error) {
                console.error('stopSession error:', error);
                this._showApiError(error);
            }
        };

        // Check if session has a linked in_progress task
        try {
            const task = await this.api('GET', `/sessions/${sessionId}/task`);
            if (task && task.status === 'in_progress') {
                showConfirmModal(
                    'Update Task Status',
                    `The task "<strong>${this.escapeHtml(task.title)}</strong>" is currently in progress. Would you like to change its status to <strong>Awaiting Approval</strong>?`,
                    async () => {
                        try {
                            await this.api('PATCH', `/projects/${task.project_id}/tasks/${task.id}/status`, { status: 'awaiting_approval' });
                            this.showToast('Success', 'Task moved to Awaiting Approval', 'success');
                        } catch (err) {
                            console.error('Failed to update task status:', err);
                            this.showToast('Error', 'Failed to update task status', 'error');
                        }
                        await doStop();
                    },
                    'Yes, update status',
                    doStop
                );
                return;
            }
        } catch {
            // No linked task or fetch failed — proceed normally
        }

        await doStop();
    }

    // ==================== SESSION GIT ====================

    openSessionGit() {
        if (!this.currentSession) return;
        const tabData = this.openTabs.get(this.currentSession);
        if (!tabData?.projectId) return;
        window.gitViewer?.open(tabData.projectId);
    }

    // ==================== SESSION TOOLS ====================

    async toggleSessionToolsPanel() {
        const panel = document.getElementById('session-tools-panel');
        if (!panel) return;
        const visible = panel.style.display !== 'none';
        if (visible) {
            panel.style.display = 'none';
            return;
        }
        panel.style.display = '';
        this.loadSessionTools();
    }

    async loadSessionTools() {
        const list = document.getElementById('session-tools-panel-list');
        const summary = document.getElementById('session-tools-panel-summary');
        const countEl = document.getElementById('session-tools-count');
        if (!list) return;

        const sessionId = this.currentSession;
        if (!sessionId) {
            list.innerHTML = '<div class="meta-empty">No session selected</div>';
            return;
        }

        list.innerHTML = '<div class="meta-empty">Loading...</div>';

        try {
            const tools = await this.api('GET', `/sessions/${sessionId}/tools`);
            const enabled = tools.filter(t => t.enabled);

            if (summary) {
                summary.textContent = `${enabled.length}/${tools.length} enabled`;
            }
            if (countEl) {
                countEl.textContent = enabled.length;
                countEl.style.display = enabled.length > 0 ? '' : 'none';
            }

            if (tools.length === 0) {
                list.innerHTML = '<div class="meta-empty">No tools configured</div>';
                return;
            }

            list.innerHTML = tools.map(t => {
                const shortDesc = t.description.length > 70 ? t.description.slice(0, 70) + '...' : t.description;
                return `<div class="session-tool-item ${t.enabled ? '' : 'disabled'}" title="${this.escapeHtml(t.description)}">
                    <span class="session-tool-status">${t.enabled ? '&#9679;' : '&#9675;'}</span>
                    <span class="tp-tool-name">${this.escapeHtml(t.name)}</span>
                    <span class="tp-tool-desc">${this.escapeHtml(shortDesc)}</span>
                </div>`;
            }).join('');
        } catch (e) {
            list.innerHTML = '<div class="meta-empty">Failed to load tools</div>';
        }
    }

    // Update session tools count badge when switching sessions
    async _updateSessionToolsBadge(sessionId) {
        const countEl = document.getElementById('session-tools-count');
        if (!countEl) return;
        try {
            const tools = await this.api('GET', `/sessions/${sessionId}/tools`);
            const enabled = tools.filter(t => t.enabled);
            countEl.textContent = enabled.length;
            countEl.style.display = enabled.length > 0 ? '' : 'none';
        } catch (e) {
            countEl.style.display = 'none';
        }
    }

    // ==================== TAB MANAGEMENT ====================

    createTabElement(sessionId, sessionName, session) {
        const tabsList = document.getElementById('terminal-tabs-list');
        if (!tabsList) return;

        const projectId = session.project_id;

        // Handle tab grouping
        let groupElement = this.tabGroups.get(projectId);

        if (this.groupingEnabled && !groupElement) {
            // Create new group
            groupElement = document.createElement('div');
            groupElement.className = 'terminal-tab-group';
            groupElement.dataset.projectId = projectId;

            const groupHeader = document.createElement('div');
            groupHeader.className = 'terminal-tab-group-header';

            const groupToggle = document.createElement('span');
            groupToggle.className = 'terminal-tab-group-toggle';
            groupToggle.textContent = '▼';

            const groupName = document.createElement('span');
            groupName.className = 'terminal-tab-group-name';
            groupName.textContent = this.getProjectName(projectId);

            groupHeader.appendChild(groupToggle);
            groupHeader.appendChild(groupName);

            const groupContent = document.createElement('div');
            groupContent.className = 'terminal-tab-group-content';

            groupElement.appendChild(groupHeader);
            groupElement.appendChild(groupContent);
            tabsList.appendChild(groupElement);

            this.tabGroups.set(projectId, groupElement);

            // Toggle group collapse
            groupHeader.addEventListener('click', () => {
                groupElement.classList.toggle('collapsed');
                groupToggle.textContent = groupElement.classList.contains('collapsed') ? '▶' : '▼';
            });
        }

        // Create tab element
        const tabDiv = document.createElement('div');
        tabDiv.className = 'terminal-tab';
        tabDiv.dataset.sessionId = sessionId;
        tabDiv.draggable = true;

        // Add status indicator
        const statusDot = document.createElement('span');
        statusDot.className = 'terminal-tab-status';
        statusDot.dataset.status = 'running';
        statusDot.title = 'Running';

        const nameContainer = document.createElement('div');
        nameContainer.className = 'terminal-tab-name';

        const nameText = document.createElement('span');
        nameText.className = 'terminal-tab-name-text';
        nameText.textContent = sessionName;
        nameContainer.appendChild(nameText);

        // Task title subtitle (desktop)
        const taskTitle = session.task_title || '';
        if (taskTitle) {
            const taskSpan = document.createElement('span');
            taskSpan.className = 'terminal-tab-task';
            taskSpan.textContent = taskTitle;
            nameContainer.appendChild(taskSpan);
        }

        // Tooltip: show full task title on hover
        const tooltipText = taskTitle || sessionName;
        this._attachSessionNameTooltip(nameContainer, tooltipText);

        // Close button
        const closeImg = document.createElement('img');
        closeImg.src = '/static/icons/close.svg';
        closeImg.className = 'terminal-tab-close';
        closeImg.alt = 'Close';

        tabDiv.appendChild(statusDot);
        tabDiv.appendChild(nameContainer);
        tabDiv.appendChild(closeImg);

        // Tab click - connect terminal if needed, then switch to session
        tabDiv.addEventListener('click', (e) => {
            if (e.target === closeImg) return; // Don't switch if clicking close
            this._activateTab(sessionId);
        });

        // Name span doesn't need special handlers anymore - clicking the tab switches sessions

        // Close button click
        closeImg.addEventListener('click', (e) => {
            e.stopPropagation();
            this.closeTab(sessionId);
        });

        // Drag-and-drop handlers
        this.setupDragHandlers(tabDiv, sessionId);

        // Add to group or directly to list
        if (this.groupingEnabled && groupElement) {
            const groupContent = groupElement.querySelector('.terminal-tab-group-content');
            groupContent.appendChild(tabDiv);
        } else {
            tabsList.appendChild(tabDiv);
        }

        return tabDiv;
    }

    setupDragHandlers(tabDiv, sessionId) {
        // Drag start - store the dragged session ID
        tabDiv.addEventListener('dragstart', (e) => {
            e.dataTransfer.effectAllowed = 'move';
            e.dataTransfer.setData('text/plain', sessionId);
            tabDiv.classList.add('dragging');
        });

        // Drag end - cleanup
        tabDiv.addEventListener('dragend', (e) => {
            tabDiv.classList.remove('dragging');
        });

        // Drag over - allow drop
        tabDiv.addEventListener('dragover', (e) => {
            e.preventDefault();
            e.dataTransfer.dropEffect = 'move';

            // Add visual indicator
            const draggingTab = document.querySelector('.terminal-tab.dragging');
            if (draggingTab && draggingTab !== tabDiv) {
                const rect = tabDiv.getBoundingClientRect();
                const midpoint = rect.top + rect.height / 2;

                if (e.clientY < midpoint) {
                    tabDiv.classList.add('drop-above');
                    tabDiv.classList.remove('drop-below');
                } else {
                    tabDiv.classList.add('drop-below');
                    tabDiv.classList.remove('drop-above');
                }
            }
        });

        // Drag leave - remove visual indicator
        tabDiv.addEventListener('dragleave', (e) => {
            tabDiv.classList.remove('drop-above', 'drop-below');
        });

        // Drop - reorder tabs
        tabDiv.addEventListener('drop', (e) => {
            e.preventDefault();
            tabDiv.classList.remove('drop-above', 'drop-below');

            const draggedSessionId = e.dataTransfer.getData('text/plain');
            if (draggedSessionId === sessionId) return;

            const draggedTab = document.querySelector(`.terminal-tab[data-session-id="${draggedSessionId}"]`);
            const targetTab = tabDiv;
            const parent = targetTab.parentElement;

            // Determine drop position
            const rect = targetTab.getBoundingClientRect();
            const midpoint = rect.top + rect.height / 2;

            if (e.clientY < midpoint) {
                // Insert before target
                parent.insertBefore(draggedTab, targetTab);
            } else {
                // Insert after target
                parent.insertBefore(draggedTab, targetTab.nextSibling);
            }

            // Save tab order to localStorage
            this.saveTabOrder();
        });
    }

    // Shows a tab's session, connecting its terminal on first use: tabs start
    // unconnected (syncSessionTabs) and get a terminal only when opened.
    _activateTab(sessionId) {
        this._abandonPendingLink();
        const tabData = this.openTabs.get(sessionId);
        if (tabData && !(tabData.connected && window.terminalManager.hasSession(sessionId))) {
            const session = this.sessions.find(s => s.id === sessionId);
            if (session) {
                window.terminalManager.connect(sessionId, tabData.sessionName, session);
                tabData.connected = true;
            }
        }
        if (window.terminalManager.hasSession(sessionId)) {
            window.terminalManager.switchToSession(sessionId);
        }
        this.currentSession = sessionId;
        this.updateTabActiveState(sessionId);
        this._updateLinkTaskButton(sessionId);
    }

    closeTab(sessionId) {
        console.log('Closing tab:', sessionId);

        // Remove tab UI
        const tabElement = document.querySelector(`.terminal-tab[data-session-id="${sessionId}"]`);
        if (tabElement) {
            tabElement.remove();
        }

        // Remove from open tabs
        this.openTabs.delete(sessionId);

        // Disconnect terminal
        window.terminalManager.disconnect(sessionId);

        // Save tabs to storage
        this.saveTabsToStorage();

        // Switch to next active session if available, otherwise show empty state
        if (this.openTabs.size > 0) {
            const nextSessionId = Array.from(this.openTabs.keys())[0];
            this.openTerminal(nextSessionId);
        } else {
            this._showSessionsEmptyState();
        }
    }

    syncSessionTabs(activeSessions) {
        // This function ensures the tab sidebar shows ALL running sessions
        // Create tabs for sessions that don't have tabs yet
        activeSessions.forEach(session => {
            // Skip if tab already exists
            const existingTab = document.querySelector(`.terminal-tab[data-session-id="${session.id}"]`);
            if (existingTab) return;

            // Create tab for this session
            const project = this.projects.find(p => p.id === session.project_id);
            const projectName = project?.name || 'Unknown';
            const tabName = session.name || `${projectName} (${new Date(session.start_time).toLocaleTimeString()})`;

            // Add to tracking (but terminal not connected yet)
            if (!this.openTabs.has(session.id)) {
                this.openTabs.set(session.id, {
                    projectName,
                    sessionName: tabName,
                    projectId: session.project_id,
                    connected: false // Track if terminal is connected
                });
            }

            // Create tab UI element
            this.createTabElement(session.id, tabName, session);
        });

        // Remove tabs for sessions that are no longer running
        let tabsRemoved = false;
        document.querySelectorAll('.terminal-tab').forEach(tab => {
            const sessionId = tab.dataset.sessionId;
            const sessionExists = activeSessions.find(s => s.id === sessionId);
            if (!sessionExists) {
                // Session ended - close the tab
                const termData = this.openTabs.get(sessionId);
                if (termData && termData.connected) {
                    // Disconnect terminal if it was connected
                    window.terminalManager.disconnect(sessionId);
                }
                this.openTabs.delete(sessionId);
                tab.remove();
                tabsRemoved = true;
            }
        });

        // If tabs were removed, switch to next session or show empty state
        if (tabsRemoved) {
            if (this.openTabs.size > 0) {
                const nextSessionId = Array.from(this.openTabs.keys())[0];
                this.openTerminal(nextSessionId);
            } else {
                this._showSessionsEmptyState();
            }
        }
    }

    updateTabActiveState(activeSessionId, options = {}) {
        this.currentSession = activeSessionId;
        document.querySelectorAll('.terminal-tab').forEach(tab => {
            if (tab.dataset.sessionId === activeSessionId) {
                tab.classList.add('active');
            } else {
                tab.classList.remove('active');
            }
        });

        // Update mobile dropdown trigger
        this.updateMobileSessionTrigger(activeSessionId);

        // Update mobile dropdown items
        document.querySelectorAll('.mobile-session-item').forEach(item => {
            if (item.dataset.sessionId === activeSessionId) {
                item.classList.add('active');
            } else {
                item.classList.remove('active');
            }
        });

        if (options.updateURL !== false && this.currentView === 'terminal') {
            this._syncURLState();
        }
    }

    updateTabStatus(sessionId, status) {
        const tab = document.querySelector(`.terminal-tab[data-session-id="${sessionId}"]`);
        if (!tab) return;

        const statusDot = tab.querySelector('.terminal-tab-status');
        if (statusDot) {
            statusDot.dataset.status = status;

            // Update tooltip
            const statusText = {
                'running': 'Running',
                'disconnected': 'Disconnected',
                'error': 'Error',
                'stopped': 'Stopped',
                'connecting': 'Connecting'
            };
            statusDot.title = statusText[status] || status;
        }

        // Update mobile dropdown trigger if this is the active session
        if (sessionId === window.terminalManager?.activeSessionId) {
            const mobileStatus = document.querySelector('.mobile-session-status');
            if (mobileStatus) {
                mobileStatus.dataset.status = status;
            }
        }

        // Update mobile dropdown item
        const mobileItem = document.querySelector(`.mobile-session-item[data-session-id="${sessionId}"]`);
        if (mobileItem) {
            const mobileStatusDot = mobileItem.querySelector('.mobile-session-item-status');
            if (mobileStatusDot) {
                mobileStatusDot.dataset.status = status;
            }
        }
    }

    getProjectName(projectId) {
        const project = this.projects.find(p => p.id === projectId);
        return project ? project.name : 'Unknown';
    }

    // ==================== STATUS LISTENER ====================

    setupStatusListener() {
        // Listen for session status changes from terminal manager
        window.addEventListener('session-status-changed', (e) => {
            const { sessionId, status } = e.detail;
            this.updateTabStatus(sessionId, status);

            // When session ends (server-confirmed), close its tab and navigate away.
            // 'disconnected' is NOT included — it means the WebSocket dropped,
            // not that the session ended. The terminal will auto-reconnect.
            if (status === 'completed' || status === 'stopped' || status === 'error') {
                setTimeout(() => {
                    if (this.openTabs.has(sessionId)) {
                        this.closeTab(sessionId);
                        this.loadSessions();
                    }
                }, 1500);
            }
        });
    }

    // ==================== MOBILE SESSION DROPDOWN ====================

    setupMobileSessionDropdown() {
        const trigger = document.getElementById('mobile-session-trigger');
        const menu = document.getElementById('mobile-session-menu');
        const closeBtn = document.getElementById('mobile-session-close');

        if (!trigger || !menu) return;

        // Toggle dropdown
        trigger.addEventListener('click', (e) => {
            e.stopPropagation();
            const isOpen = !menu.classList.contains('hidden');

            if (isOpen) {
                this.closeMobileSessionMenu();
            } else {
                this.openMobileSessionMenu();
            }
        });

        // Close button
        closeBtn?.addEventListener('click', (e) => {
            e.stopPropagation();
            this.closeMobileSessionMenu();
        });

        // Close on outside click
        document.addEventListener('click', (e) => {
            if (!menu.classList.contains('hidden') &&
                !trigger.contains(e.target) &&
                !menu.contains(e.target)) {
                this.closeMobileSessionMenu();
            }
        });

        // Close on escape key
        document.addEventListener('keydown', (e) => {
            if (e.key === 'Escape' && !menu.classList.contains('hidden')) {
                this.closeMobileSessionMenu();
            }
        });
    }

    openMobileSessionMenu() {
        const trigger = document.getElementById('mobile-session-trigger');
        const menu = document.getElementById('mobile-session-menu');

        menu.classList.remove('hidden');
        trigger.classList.add('open');

        // Populate menu with current sessions
        this.renderMobileSessionList();
    }

    closeMobileSessionMenu() {
        const trigger = document.getElementById('mobile-session-trigger');
        const menu = document.getElementById('mobile-session-menu');

        menu.classList.add('hidden');
        trigger.classList.remove('open');
    }

    renderMobileSessionList() {
        const listContainer = document.getElementById('mobile-session-list');
        if (!listContainer) return;

        listContainer.innerHTML = '';

        if (this.openTabs.size === 0) {
            listContainer.innerHTML = '<div class="empty-state">No active sessions</div>';
            return;
        }

        // Group sessions by project
        const sessionsByProject = new Map();

        this.openTabs.forEach((tabData, sessionId) => {
            const projectId = tabData.projectId || 'default';
            if (!sessionsByProject.has(projectId)) {
                sessionsByProject.set(projectId, []);
            }
            sessionsByProject.get(projectId).push({ sessionId, ...tabData });
        });

        // Render groups
        sessionsByProject.forEach((sessions, projectId) => {
            const projectName = this.getProjectName(projectId);

            if (this.groupingEnabled && sessionsByProject.size > 1) {
                // Create group
                const groupDiv = document.createElement('div');
                groupDiv.className = 'mobile-session-group';

                const groupHeader = document.createElement('div');
                groupHeader.className = 'mobile-session-group-header';

                const groupToggle = document.createElement('span');
                groupToggle.className = 'mobile-session-group-toggle';
                groupToggle.textContent = '▼';

                const groupName = document.createElement('span');
                groupName.className = 'mobile-session-group-name';
                groupName.textContent = projectName;

                groupHeader.appendChild(groupToggle);
                groupHeader.appendChild(groupName);

                const groupContent = document.createElement('div');
                groupContent.className = 'mobile-session-group-content';

                // Toggle collapse
                groupHeader.addEventListener('click', (e) => {
                    e.stopPropagation();
                    groupDiv.classList.toggle('collapsed');
                    groupToggle.textContent = groupDiv.classList.contains('collapsed') ? '▶' : '▼';
                });

                // Add sessions to group
                sessions.forEach(session => {
                    const item = this.createMobileSessionItem(session.sessionId, session);
                    groupContent.appendChild(item);
                });

                groupDiv.appendChild(groupHeader);
                groupDiv.appendChild(groupContent);
                listContainer.appendChild(groupDiv);
            } else {
                // Flat list
                sessions.forEach(session => {
                    const item = this.createMobileSessionItem(session.sessionId, session);
                    listContainer.appendChild(item);
                });
            }
        });
    }

    createMobileSessionItem(sessionId, sessionData) {
        const itemDiv = document.createElement('div');
        itemDiv.className = 'mobile-session-item';
        itemDiv.dataset.sessionId = sessionId;

        // Active state
        if (sessionId === window.terminalManager?.activeSessionId) {
            itemDiv.classList.add('active');
        }

        // Status indicator
        const statusDot = document.createElement('span');
        statusDot.className = 'mobile-session-item-status';

        // Get current status from tab
        const tab = document.querySelector(`.terminal-tab[data-session-id="${sessionId}"]`);
        const currentStatus = tab?.querySelector('.terminal-tab-status')?.dataset.status || 'running';
        statusDot.dataset.status = currentStatus;

        // Session labels (project + name)
        const labelsDiv = document.createElement('div');
        labelsDiv.className = 'mobile-session-item-labels';

        const projectSpan = document.createElement('span');
        projectSpan.className = 'mobile-session-item-project';
        projectSpan.textContent = sessionData.projectName || '';

        const nameSpan = document.createElement('span');
        nameSpan.className = 'mobile-session-item-name';
        nameSpan.textContent = sessionData.sessionName;

        labelsDiv.appendChild(projectSpan);
        labelsDiv.appendChild(nameSpan);

        // Close button
        const closeBtn = document.createElement('div');
        closeBtn.className = 'mobile-session-item-close';
        closeBtn.innerHTML = '<img src="/static/icons/close.svg" width="16" height="16" alt="Close" />';

        // Click to switch session
        itemDiv.addEventListener('click', (e) => {
            if (e.target.closest('.mobile-session-item-close')) {
                return; // Don't switch if clicking close
            }

            // Switch to session
            this._activateTab(sessionId);
            this.updateMobileSessionTrigger(sessionId);
            this.closeMobileSessionMenu();
        });

        // Close button handler
        closeBtn.addEventListener('click', (e) => {
            e.stopPropagation();
            this.closeTab(sessionId);
            this.renderMobileSessionList();
        });

        itemDiv.appendChild(statusDot);
        itemDiv.appendChild(labelsDiv);
        itemDiv.appendChild(closeBtn);

        return itemDiv;
    }

    updateMobileSessionTrigger(sessionId) {
        const nameEl = document.getElementById('mobile-session-name');
        const projectEl = document.getElementById('mobile-session-project');
        const statusDot = document.querySelector('.mobile-session-status');

        if (!nameEl || !statusDot) return;

        const tabData = this.openTabs.get(sessionId);
        if (tabData) {
            nameEl.textContent = tabData.sessionName;
            if (projectEl) {
                projectEl.textContent = tabData.projectName || '';
            }

            // Update status
            const tab = document.querySelector(`.terminal-tab[data-session-id="${sessionId}"]`);
            const currentStatus = tab?.querySelector('.terminal-tab-status')?.dataset.status || 'running';
            statusDot.dataset.status = currentStatus;
        }
    }

    getProjectName(projectId) {
        const project = this.projects.find(p => p.id === projectId);
        return project?.name || 'Unknown Project';
    }

    // ==================== MOBILE TERMINAL INPUT ====================

    // All edits and the final Enter share this draft through their wire IDs.
    _mobileDraft(input, sessionId) {
        if (input._draft?.sessionId !== sessionId) input._draft = { sessionId };
        return input._draft;
    }

    resetMobileTerminalInput(input = document.getElementById('mobile-terminal-input')) {
        if (!input) return;
        input._draft = null;
        input._lastSyncedValue = '';
        input.value = '';
        input.style.height = '44px';
        input.style.overflow = 'hidden';
    }

    setupMobileTerminalInput() {
        const input = document.getElementById('mobile-terminal-input');
        const sendBtn = document.getElementById('mobile-terminal-send');

        if (!input || !sendBtn) return;
        flog('MOBILE-INPUT', 'setupMobileTerminalInput: initialized');

        // Track what the terminal currently has (synced value)
        input._draft = null;
        input._lastSyncedValue = '';

        // Real-time sync: forward every input change to the terminal.
        // ALL events are deferred by one tick (setTimeout(0)) to batch rapid
        // sequences like iOS period shortcut (backspace + "." + " " in one tick).
        // After the tick, compare _lastSyncedValue with input.value and send
        // the minimal diff.
        input.addEventListener('input', () => {
            const immediateVal = input.value;
            flog('MOBILE-INPUT', `input event fired, immediate value="${immediateVal}" (len=${immediateVal.length}), _lastSynced="${input._lastSyncedValue}" (len=${(input._lastSyncedValue||'').length}), syncPending=${!!input._syncPending}`);

            if (input._syncPending) {
                flog('MOBILE-INPUT', 'input event SKIPPED — syncPending=true');
                return; // already scheduled
            }
            input._syncPending = true;
            setTimeout(() => {
                input._syncPending = false;
                const newVal = input.value;
                const oldVal = input._lastSyncedValue || '';
                const sessionId = window.terminalManager?.activeSessionId;
                flog('MOBILE-INPUT', `deferred tick: newVal="${newVal}" (len=${newVal.length}), oldVal="${oldVal}" (len=${oldVal.length}), sessionId=${sessionId}`);

                if (!sessionId) {
                    flog('MOBILE-INPUT', 'deferred tick ABORT — no activeSessionId');
                    return;
                }
                const tm = window.terminalManager;

                if (tm?.codexSlashPalette?.open && tm.codexSlashPalette.sessionId === sessionId) {
                    if (newVal !== oldVal) {
                        if (newVal.length < oldVal.length) {
                            for (let i = 0; i < oldVal.length - newVal.length; i++) {
                                tm.codexSlashPalette.consume('\x7f');
                            }
                        } else if (newVal.startsWith(oldVal)) {
                            tm.codexSlashPalette.consume(newVal.substring(oldVal.length));
                        } else {
                            for (let i = 0; i < oldVal.length; i++) {
                                tm.codexSlashPalette.consume('\x7f');
                            }
                            tm.codexSlashPalette.consume(newVal);
                        }
                    }
                    this.resetMobileTerminalInput(input);
                    return;
                }

                if (oldVal === '' && newVal.startsWith('/') && tm?._handleCodexSlashInput?.(sessionId, '/')) {
                    const rest = newVal.substring(1);
                    if (rest) {
                        tm.codexSlashPalette.consume(rest);
                    }
                    this.resetMobileTerminalInput(input);
                    return;
                }

                if (newVal === oldVal) {
                    flog('MOBILE-INPUT', 'deferred tick SKIP — no change');
                    return;
                }

                // Find common prefix
                let prefixLen = 0;
                const minLen = Math.min(oldVal.length, newVal.length);
                while (prefixLen < minLen && oldVal[prefixLen] === newVal[prefixLen]) {
                    prefixLen++;
                }
                const bsCount = oldVal.length - prefixLen;
                const newSuffix = newVal.substring(prefixLen);
                flog('MOBILE-INPUT', `diff: prefixLen=${prefixLen}, bsCount=${bsCount}, newSuffix="${newSuffix}" (len=${newSuffix.length})`);

                const draft = this._mobileDraft(input, sessionId);
                let synced = true;
                if (bsCount === 0 && newSuffix.length > 0) {
                    flog('MOBILE-INPUT', `SEND additive: "${newSuffix}"`);
                    synced = tm.sendInputToSession(sessionId, newSuffix, draft);
                } else if (bsCount > 0 && newSuffix.length === 0) {
                    flog('MOBILE-INPUT', `SEND ${bsCount} backspaces`);
                    synced = tm.sendInputToSession(sessionId, '\x7f'.repeat(bsCount), draft);
                } else if (bsCount > 0 && newSuffix.length > 0) {
                    flog('MOBILE-INPUT', `SEND complex_edit: bs=${bsCount}, text="${newSuffix}"`);
                    synced = tm.sendComplexEdit(sessionId, bsCount, newSuffix, draft);
                }
                if (!synced) {
                    flog('MOBILE-INPUT', 'not sent — keeping _lastSyncedValue');
                    return;
                }

                flog('MOBILE-INPUT', `_lastSyncedValue updated: "${oldVal}" -> "${newVal}"`);
                input._lastSyncedValue = newVal;
            }, 0);

            // Auto-resize textarea
            const prevHeight = input.style.height;
            input.style.height = '44px';
            input.style.overflow = 'hidden';
            if (input.scrollHeight > input.clientHeight) {
                const newHeight = Math.min(input.scrollHeight, 120) + 'px';
                input.style.height = newHeight;
                input.style.overflow = 'auto';
                if (prevHeight !== newHeight) {
                    flog('MOBILE-INPUT', `auto-resize: ${prevHeight} -> ${newHeight}`);
                }
            }
        });

        // Enter sends \r to terminal (text is already there via real-time sync)
        input.addEventListener('keydown', (e) => {
            if (e.key === 'Enter' && !e.shiftKey) {
                e.preventDefault();
                const tm = window.terminalManager;
                if (tm?.codexSlashPalette?.open && tm.codexSlashPalette.sessionId === tm.activeSessionId) {
                    tm.codexSlashPalette.consume('\r');
                    this.resetMobileTerminalInput(input);
                    return;
                }
                flog('MOBILE-INPUT', `Enter pressed, calling sendMobileTerminalInput. value="${input.value}"`);
                this.sendMobileTerminalInput();
            } else if (e.key === 'Escape') {
                const tm = window.terminalManager;
                if (tm?.codexSlashPalette?.open && tm.codexSlashPalette.sessionId === tm.activeSessionId) {
                    e.preventDefault();
                    tm.codexSlashPalette.consume('\x1b');
                    this.resetMobileTerminalInput(input);
                }
            }
        });

        // Send button sends Enter to terminal
        sendBtn.addEventListener('click', () => {
            const tm = window.terminalManager;
            if (tm?.codexSlashPalette?.open && tm.codexSlashPalette.sessionId === tm.activeSessionId) {
                tm.codexSlashPalette.consume('\r');
                this.resetMobileTerminalInput(input);
                return;
            }
            flog('MOBILE-INPUT', `Send button clicked. value="${input.value}"`);
            this.sendMobileTerminalInput();
        });

        // Expand button opens full-screen editor
        const expandBtn = document.getElementById('btn-mobile-expand-editor');
        expandBtn?.addEventListener('click', () => {
            flog('MOBILE-INPUT', `Expand button clicked. value="${input.value}"`);
            this.openMobileEditor();
        });

        // Setup mobile editor buttons
        this.setupMobileEditor();

        // Setup mobile special keys bar
        this.setupMobileSpecialKeys();

        // Setup quick commands popup

    }

    setupMobileEditor() {
        const closeBtn = document.getElementById('mobile-editor-close');
        const sendBtn = document.getElementById('mobile-editor-send');
        const voiceBtn = document.getElementById('mobile-editor-voice');

        closeBtn?.addEventListener('click', () => {
            this._closeEditor();
        });

        sendBtn?.addEventListener('click', () => {
            this._sendFromEditor();
        });

        voiceBtn?.addEventListener('click', () => {
            if (window.voiceInput) {
                const textarea = document.getElementById('mobile-editor-textarea');
                window.voiceInput.startRecordingWithCallback((text) => {
                    if (textarea) {
                        const current = textarea.value;
                        textarea.value = current.length > 0 ? current + ' ' + text : text;
                    }
                });
            }
        });
    }

    /**
     * Get the SV view for the current editor context, if any.
     */
    _getEditorSVView() {
        const sid = this._svEditorSessionId;
        if (sid && window.structuredView) {
            return window.structuredView.views.get(sid) ?? null;
        }
        return null;
    }

    /**
     * Send text from the full-screen editor.
     * Context-aware: syncs with SV textarea (desktop) or mobile input.
     */
    _sendFromEditor() {
        const editorTextarea = document.getElementById('mobile-editor-textarea');
        const editor = document.getElementById('mobile-text-editor');
        if (!editorTextarea) return;

        const text = editorTextarea.value.trim();
        const svView = this._getEditorSVView();
        flog('EDITOR', `_sendFromEditor: text="${text}" (len=${text.length}), svContext=${!!svView?.textarea}, _svEditorSessionId=${this._svEditorSessionId}`);

        if (svView?.textarea && text) {
            flog('EDITOR', `SV context: copying to SV textarea and calling sendToTerminal`);
            svView.textarea.value = text;
            if (!svView.sendToTerminal()) return; // not sent: keep the editor open
        } else if (text) {
            const sessionId = window.terminalManager?.activeSessionId;
            const input = document.getElementById('mobile-terminal-input');
            const prevLen = input?.value?.length ?? 0;
            flog('EDITOR', `Mobile context: clear+text+enter to sessionId=${sessionId}, prevLen=${prevLen}`);
            if (sessionId) {
                window.terminalManager.suppressMobileSync(800);
                // Send button: text and Enter as separate writes
                if (!window.terminalManager.submitTerminalLine(sessionId, text)) return; // keep the editor open
            }
        }

        editorTextarea.value = '';
        const input = document.getElementById('mobile-terminal-input');
        if (input) {
            flog('EDITOR', `clearing mobile input: old value="${input.value}", old _lastSynced="${input._lastSyncedValue}"`);
            input.value = '';
            input._draft = null;
            input._lastSyncedValue = '';
            input.style.height = '44px';
            input.style.overflow = 'hidden';
        }
        if (editor) editor.classList.add('hidden');
        flog('EDITOR', `_sendFromEditor done, _svEditorSessionId cleared`);
        this._svEditorSessionId = null;
    }

    /**
     * Close the full-screen editor.
     * Context-aware: preserves text back to SV textarea or mobile input.
     */
    _closeEditor() {
        const editorTextarea = document.getElementById('mobile-editor-textarea');
        const editor = document.getElementById('mobile-text-editor');
        if (!editorTextarea || !editor) return;

        const svView = this._getEditorSVView();
        const text = editorTextarea.value;
        flog('EDITOR', `_closeEditor: text="${text}" (len=${text.length}), svContext=${!!svView?.textarea}, _svEditorSessionId=${this._svEditorSessionId}`);

        if (svView?.textarea) {
            flog('EDITOR', `SV context: preserving text back to SV textarea. old svTextarea="${svView.textarea.value}"`);
            svView.textarea.value = text;
            svView.textarea.style.height = 'auto';
            svView.textarea.style.height = Math.min(svView.textarea.scrollHeight, 150) + 'px';
        } else {
            const input = document.getElementById('mobile-terminal-input');
            const sessionId = window.terminalManager?.activeSessionId;
            const prevText = input?.value ?? '';
            const delays = this.getInputDelays(sessionId, 'mobile');
            let synced = true;
            flog('EDITOR', `Mobile context: syncing to terminal sessionId=${sessionId}, prevText="${prevText}" (len=${prevText.length})`);
            if (sessionId) {
                // Suppress mobile sync to prevent terminal echo from clobbering input
                window.terminalManager.suppressMobileSync(800);
                // Atomic replace: backspaces + new text handled server-side
                synced = window.terminalManager.replaceTerminalLine(sessionId, text, prevText.length, input && this._mobileDraft(input, sessionId));
                flog('EDITOR', `_closeEditor: replaceTerminalLine sent (atomic)`);
            }
            if (input) {
                flog('EDITOR', `updating mobile input: old="${input.value}", new="${text}", _lastSynced: "${input._lastSyncedValue}" -> "${text}"`);
                input.value = text;
                if (synced) input._lastSyncedValue = text;
                input.style.height = '44px';
                input.style.overflow = 'hidden';
                if (input.scrollHeight > input.clientHeight) {
                    input.style.height = Math.min(input.scrollHeight, 120) + 'px';
                    input.style.overflow = 'auto';
                }
            }
        }

        editor.classList.add('hidden');
        flog('EDITOR', `_closeEditor done, _svEditorSessionId cleared`);
        this._svEditorSessionId = null;
    }

    openMobileEditor() {
        const editor = document.getElementById('mobile-text-editor');
        const textarea = document.getElementById('mobile-editor-textarea');
        const input = document.getElementById('mobile-terminal-input');

        if (!editor || !textarea) return;

        const srcValue = input?.value ?? '';
        flog('EDITOR', `openMobileEditor: mobile input value="${srcValue}" (len=${srcValue.length}), _lastSynced="${input?._lastSyncedValue}"`);

        // Mobile context — no SV session
        this._svEditorSessionId = null;
        textarea.value = srcValue;
        editor.classList.remove('hidden');
        flog('EDITOR', `openMobileEditor: editor shown, textarea set to "${srcValue}"`);

        setTimeout(() => {
            textarea.focus();
            textarea.selectionStart = textarea.value.length;
            textarea.selectionEnd = textarea.value.length;
        }, 50);
    }

    /**
     * Open the full-screen editor for a desktop SV input.
     */
    openSVEditor(sessionId) {
        const editor = document.getElementById('mobile-text-editor');
        const editorTextarea = document.getElementById('mobile-editor-textarea');
        if (!editor || !editorTextarea) return;

        const svView = window.structuredView?.views?.get(sessionId);
        if (!svView?.textarea) return;

        const svText = svView.textarea.value;
        flog('EDITOR', `openSVEditor: sessionId=${sessionId}, SV textarea value="${svText}" (len=${svText.length})`);

        this._svEditorSessionId = sessionId;
        editorTextarea.value = svText;
        editor.classList.remove('hidden');
        flog('EDITOR', `openSVEditor: editor shown, _svEditorSessionId=${sessionId}`);

        setTimeout(() => {
            editorTextarea.focus();
            editorTextarea.selectionStart = editorTextarea.value.length;
            editorTextarea.selectionEnd = editorTextarea.value.length;
        }, 50);
    }

    setupMobileSpecialKeys() {
        const keysBar = document.getElementById('mobile-terminal-keys-bar');
        if (!keysBar) return;

        const keyMap = {
            'shift-tab': '\x1b[Z',
            'esc': '\x1b',
            'up': '\x1b[A',
            'down': '\x1b[B',
            'left': '\x1b[D',
            'right': '\x1b[C',
            'ctrl-c': '\x03',
        };

        keysBar.addEventListener('click', (e) => {
            const btn = e.target.closest('.mobile-key-btn');
            if (!btn) return;

            const key = btn.dataset.key;
            const sequence = keyMap[key];
            if (sequence && window.terminalManager) {
                const tm = window.terminalManager;
                if (tm.codexSlashPalette?.open && tm.codexSlashPalette.sessionId === tm.activeSessionId) {
                    tm.codexSlashPalette.consume(sequence);
                    this.resetMobileTerminalInput();
                    return;
                }
                const termData = tm.activeSessionId ? tm.terminals.get(tm.activeSessionId) : null;
                const savedViewportY = termData?.terminal?.buffer?.active?.viewportY ?? 0;

                tm.sendInput(sequence);

                // Claude Code's first mode switch emits ~28 \r\n that push content
                // into scrollback. Detect viewport displacement and restore position.
                if (termData?.terminal) {
                    const term = termData.terminal;
                    const disp = term.onWriteParsed(() => {
                        const currentY = term.buffer.active.viewportY;
                        if (currentY > savedViewportY) {
                            term.scrollLines(-(currentY - savedViewportY));
                        }
                    });
                    setTimeout(() => disp.dispose(), 2000);
                }
            }
        });
    }

    _isRemoteSession(sessionId) {
        const tabData = this.openTabs.get(sessionId);
        if (tabData && tabData.projectId) {
            const project = this.projects.find(p => p.id === tabData.projectId);
            if (project) return project.type === 'remote';
        }
        const session = this.sessions.find(s => s.id === sessionId);
        if (session) {
            const project = this.projects.find(p => p.id === session.project_id);
            if (project) return project.type === 'remote';
        }
        return false;
    }

    getInputDelays(sessionId, context = 'mobile') {
        const isRemote = this._isRemoteSession(sessionId);
        switch (context) {
            case 'quick':
                return { ctrlUToText: isRemote ? 300 : 50, textToEnter: isRemote ? 1500 : 1000 };
            case 'mobile':
                return { ctrlUToText: isRemote ? 300 : 50, textToEnter: isRemote ? 1200 : 700 };
            case 'voice':
                return { ctrlUToText: isRemote ? 300 : 50, textToEnter: isRemote ? 300 : 50 };
            default:
                return { ctrlUToText: isRemote ? 300 : 50, textToEnter: isRemote ? 1200 : 700 };
        }
    }

    sendQuickCommand(command) {
        if (!window.terminalManager) return;

        const targetSessionId = window.terminalManager.activeSessionId;
        if (!targetSessionId) return;

        flog('QUICK-CMD', `sendQuickCommand: command="${command}", sessionId=${targetSessionId}`);
        // Send button: text and Enter as separate writes
        window.terminalManager.submitTerminalLine(targetSessionId, command);
    }

    sendMobileTerminalInput() {
        const input = document.getElementById('mobile-terminal-input');
        if (!input) return;

        const sessionId = window.terminalManager?.activeSessionId;
        if (!sessionId) return;

        const tm = window.terminalManager;
        flog('MOBILE-SEND', `sendMobileTerminalInput: value="${input.value}", _lastSynced="${input._lastSyncedValue}", sessionId=${sessionId}`);

        // Text is normally in the terminal via real-time char-by-char sync, so
        // Enter alone submits it. Text that could not be synced (typed while
        // the session switched harnesses) goes whole, over what was synced.
        const synced = input._lastSyncedValue || '';
        const draft = this._mobileDraft(input, sessionId);
        let sent;
        if (input.value === synced) {
            sent = tm.sendInputToSession(sessionId, '\r', draft);
        } else {
            sent = (!synced || tm.sendComplexEdit(sessionId, synced.length, '', draft)) && tm.submitTerminalLine(sessionId, input.value, draft);
        }
        if (!sent) return; // the text stays in the bar
        draft.submitted = true;
        draft.text = input.value;

        flog('MOBILE-SEND', `sent \\r, clearing input. old value="${input.value}"`);
        this.resetMobileTerminalInput(input);
    }

    // ==================== LOCALSTORAGE PERSISTENCE ====================

    saveTabOrder() {
        const tabs = Array.from(document.querySelectorAll('.terminal-tab'));
        const order = tabs.map(tab => tab.dataset.sessionId);
        localStorage.setItem('openpoet-tab-order', JSON.stringify(order));
    }

    restoreTabOrder() {
        const orderJson = localStorage.getItem('openpoet-tab-order');
        if (!orderJson) return;

        try {
            const order = JSON.parse(orderJson);
            const tabsList = document.getElementById('terminal-tabs-list');

            order.forEach(sessionId => {
                const tab = document.querySelector(`.terminal-tab[data-session-id="${sessionId}"]`);
                if (tab) {
                    tabsList.appendChild(tab);
                }
            });
        } catch (e) {
            console.error('Failed to restore tab order:', e);
        }
    }

    saveTabsToStorage() {
        const tabsState = [];

        this.openTabs.forEach((tabData, sessionId) => {
            const customName = window.terminalManager.getSessionName(sessionId);
            tabsState.push({
                sessionId,
                projectName: tabData.projectName,
                sessionName: customName
            });
        });

        try {
            localStorage.setItem('openpoet-tabs-state', JSON.stringify({
                tabs: tabsState,
                activeSessionId: window.terminalManager.activeSessionId,
                timestamp: Date.now()
            }));
        } catch (e) {
            console.warn('saveTabsToStorage: localStorage quota exceeded, cleaning up stale data');
            window.hookManager?.cleanupStaleToolEvents(10);
            try {
                localStorage.setItem('openpoet-tabs-state', JSON.stringify({
                    tabs: tabsState,
                    activeSessionId: window.terminalManager.activeSessionId,
                    timestamp: Date.now()
                }));
            } catch (e2) {
                console.error('saveTabsToStorage: still failed after cleanup', e2);
            }
        }
    }

    async restoreTabsFromStorage() {
        const stateJson = localStorage.getItem('openpoet-tabs-state');
        if (!stateJson) return;

        try {
            const state = JSON.parse(stateJson);

            // Check if state is not too old (24 hours)
            const maxAge = 24 * 60 * 60 * 1000;
            if (Date.now() - state.timestamp > maxAge) {
                localStorage.removeItem('openpoet-tabs-state');
                return;
            }

            // Check if a session is currently being opened manually
            if (this.pendingSessionOpen) {
                const elapsed = Date.now() - this.pendingSessionOpen.timestamp;
                if (elapsed < 5000) {
                    console.log('[restoreTabsFromStorage] Skipping - session being opened manually:', this.pendingSessionOpen.sessionId);
                    return;
                }
            }

            // The saved tabs whose session is still running. Their tabs already
            // exist, unconnected and named after the backend session:
            // loadSessions() -> syncSessionTabs() made one per running session.
            const restorable = [];
            for (const tabData of state.tabs || []) {
                // Skip recently created sessions (they're already being opened)
                if (this.recentlyCreatedSessions.has(tabData.sessionId)) {
                    console.log('[restoreTabsFromStorage] Skipping recently created session:', tabData.sessionId);
                    continue;
                }
                const session = this.sessions.find(s => s.id === tabData.sessionId);
                if (session && session.status === 'running' && this.openTabs.has(session.id)) {
                    restorable.push(session.id);
                }
            }

            // Only the tab the user was on connects now. Opening every saved
            // tab in turn made startup wait on each one (a full session-list
            // reload plus a history replay per tab). The others connect when
            // the user opens them; their pending prompts load in background.
            if (restorable.length > 0) {
                let activeId = null;
                if (this.pendingSessionOpen && this.pendingSessionOpen.sessionId !== state.activeSessionId) {
                    console.log('[restoreTabsFromStorage] Not restoring active tab - session being opened:', this.pendingSessionOpen.sessionId);
                } else {
                    activeId = restorable.includes(state.activeSessionId) ? state.activeSessionId : restorable[0];
                    // Let the session list and tabs paint before the terminal
                    // is built (xterm setup is a long task). The timeout
                    // covers a background browser tab, where rAF never fires.
                    await new Promise(resolve => {
                        requestAnimationFrame(() => setTimeout(resolve, 0));
                        setTimeout(resolve, 100);
                    });
                    await this.openTerminal(activeId);
                }
                this._prefetchTabStateInBackground(restorable.filter(id => id !== activeId));
            }

            // Restore tab order
            this.restoreTabOrder();

            // If tabs were restored, switch to terminal view
            if (this.openTabs.size > 0) {
                document.querySelectorAll('.view').forEach(v => v.classList.remove('active'));
                document.getElementById('view-terminal').classList.add('active');
                this.currentView = 'terminal';
                this._updateNavForTerminal();
            }

        } catch (e) {
            console.error('Failed to restore tabs from storage:', e);
            localStorage.removeItem('openpoet-tabs-state');
        }
    }

    // Loads, in the background, the light per-session state a connected
    // terminal used to fetch on open: pending permission requests and recent
    // tool events (HookManager.restoreFromServer), so a prompt waiting in an
    // unopened tab still surfaces. The terminal itself (xterm instance plus
    // history replay, the expensive part) is only created when the tab is
    // opened. At most PREFETCH_CONCURRENCY requests are in flight, each
    // started when the browser is idle.
    async _prefetchTabStateInBackground(sessionIds) {
        const hooks = window.hookManager;
        if (!hooks || sessionIds.length === 0) return;
        const PREFETCH_CONCURRENCY = 3;
        const idle = () => new Promise(resolve => {
            if (window.requestIdleCallback) requestIdleCallback(() => resolve(), { timeout: 2000 });
            else setTimeout(resolve, 100);
        });
        const queue = [...sessionIds];
        const worker = async () => {
            while (queue.length > 0) {
                const sessionId = queue.shift();
                await idle();
                // Opened meanwhile: its terminal fetched this state on connect.
                if (window.terminalManager?.hasSession(sessionId) || !this.openTabs.has(sessionId)) continue;
                try {
                    const resp = await fetch(`/api/hooks/pending/${sessionId}`);
                    if (resp.ok) hooks.restoreFromServer(await resp.json(), sessionId);
                } catch (err) {
                    console.warn('[prefetchTabState] failed for', sessionId, err);
                }
            }
        };
        await Promise.all(Array.from({ length: Math.min(PREFETCH_CONCURRENCY, queue.length) }, worker));
    }

    // ==================== KEYBOARD SHORTCUTS ====================

    setupKeyboardShortcuts() {
        document.addEventListener('keydown', (e) => {
            // Only handle shortcuts when terminal view is active
            const terminalView = document.getElementById('view-terminal');
            if (!terminalView?.classList.contains('active')) return;

            // Don't handle shortcuts when editing tab name
            if (e.target.classList.contains('terminal-tab-name-input')) return;

            // Ctrl/Cmd + Tab - Next tab
            if ((e.ctrlKey || e.metaKey) && e.key === 'Tab' && !e.shiftKey) {
                e.preventDefault();
                this.switchToNextTab();
            }

            // Ctrl/Cmd + Shift + Tab - Previous tab
            if ((e.ctrlKey || e.metaKey) && e.key === 'Tab' && e.shiftKey) {
                e.preventDefault();
                this.switchToPreviousTab();
            }

            // Ctrl/Cmd + W - Close current tab
            if ((e.ctrlKey || e.metaKey) && e.key === 'w') {
                e.preventDefault();
                const activeSessionId = window.terminalManager.activeSessionId;
                if (activeSessionId) {
                    this.closeTab(activeSessionId);
                }
            }

            // Ctrl/Cmd + 1-9 - Switch to tab by number
            if ((e.ctrlKey || e.metaKey) && e.key >= '1' && e.key <= '9') {
                e.preventDefault();
                const tabIndex = parseInt(e.key) - 1;
                this.switchToTabByIndex(tabIndex);
            }

            // Ctrl/Cmd + Shift + L - Link Task to session
            if ((e.ctrlKey || e.metaKey) && e.shiftKey && e.key === 'L') {
                e.preventDefault();
                const activeSessionId = window.terminalManager?.activeSessionId;
                if (activeSessionId) {
                    const linkItem = document.getElementById('task-menu-link');
                    if (linkItem && linkItem.style.display !== 'none') {
                        this.showLinkTaskModal(activeSessionId);
                    }
                }
            }
        });
    }

    switchToNextTab() {
        const sessionIds = Array.from(this.openTabs.keys());
        if (sessionIds.length === 0) return;

        const currentIndex = sessionIds.indexOf(window.terminalManager.activeSessionId);
        const nextIndex = (currentIndex + 1) % sessionIds.length;

        this._activateTab(sessionIds[nextIndex]);
    }

    switchToPreviousTab() {
        const sessionIds = Array.from(this.openTabs.keys());
        if (sessionIds.length === 0) return;

        const currentIndex = sessionIds.indexOf(window.terminalManager.activeSessionId);
        const prevIndex = (currentIndex - 1 + sessionIds.length) % sessionIds.length;

        this._activateTab(sessionIds[prevIndex]);
    }

    switchToTabByIndex(index) {
        const sessionIds = Array.from(this.openTabs.keys());
        if (index >= 0 && index < sessionIds.length) {
            this._activateTab(sessionIds[index]);
        }
    }

    // Config
    async loadConfig() {
        try {
            this.skills = await this.api('GET', '/config/skills');
            this.mcpServers = await this.api('GET', '/config/mcps');
            this.agents = await this.api('GET', '/config/agents');
            this.settings = await this.api('GET', '/config/settings');
            this.aiConfigs = await this.api('GET', '/config/ai-configs');
            const assignments = await this.api('GET', '/config/ai-config-assignments');
            this.aiConfigAssignments = {};
            for (const a of (assignments || [])) {
                this.aiConfigAssignments[a.slot] = (a.config_id && a.config_id.Valid) ? a.config_id.Int64 : null;
            }
            this.renderConfig();
        } catch (error) {
            this._showApiError(error);
        }
    }

    renderConfig() {
        const container = document.getElementById('config-content');
        if (!container) return;

        const activeTab = document.querySelector('.tab-btn.active')?.dataset.tab || 'skills';

        let content = '';
        switch (activeTab) {
            case 'skills':
                content = this.renderSkillsConfig();
                break;
            case 'mcps':
                content = this.renderMCPsConfig();
                break;
            case 'ai-providers':
                content = this.renderAIProvidersConfig();
                break;
            case 'agents':
                content = this.renderAgentsConfig();
                break;
            case 'settings':
                content = this.renderSettingsConfig();
                break;
            case 'tokens':
                content = `<div style="display:flex;align-items:center;justify-content:space-between;padding:0 4px;margin-bottom:12px">
                    <h2 style="margin:0;font-size:1.2rem">Token Usage</h2>
                    <button class="btn btn-danger-outline btn-sm" onclick="app.clearTokenUsage()" title="Clear token usage data">
                        <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M3 6h18"/><path d="M19 6v14a2 2 0 01-2 2H7a2 2 0 01-2-2V6"/><path d="M8 6V4a2 2 0 012-2h4a2 2 0 012 2v2"/></svg>
                        Clear
                    </button>
                </div>
                <div id="token-usage-global-content"></div>`;
                break;
        }

        container.innerHTML = content;
        if (activeTab === 'tokens') {
            this.loadGlobalTokenUsage(30);
        }
        if (activeTab === 'settings') {
            this.loadDeciQueueConnections();
            this.loadDecisionAgentNames();
            this.loadAutomationClients?.();
        }
        this._restoreScrollTop('config-content', this._viewState['config']?.scrollTop);
    }

    renderSkillsConfig() {
        // Filter skills by search and category
        const searchTerm = (this._skillSearch || '').toLowerCase();
        const filterCategory = this._skillFilterCategory || '';
        const filterStatus = this._skillFilterStatus || '';

        let filtered = this.skills;
        if (searchTerm) {
            filtered = filtered.filter(s => s.name.toLowerCase().includes(searchTerm) || s.content.toLowerCase().includes(searchTerm));
        }
        if (filterCategory) {
            filtered = filtered.filter(s => s.category === filterCategory);
        }
        if (filterStatus === 'enabled') {
            filtered = filtered.filter(s => s.enabled);
        } else if (filterStatus === 'disabled') {
            filtered = filtered.filter(s => !s.enabled);
        }

        // Get unique categories
        const categories = [...new Set(this.skills.map(s => s.category).filter(c => c))];

        const skillCards = filtered.length === 0
            ? `<div class="skills-empty-state">
                <svg width="48" height="48" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" style="opacity:0.4; margin-bottom: 12px;">
                    <path d="M12 6.253v13m0-13C10.832 5.477 9.246 5 7.5 5S4.168 5.477 3 6.253v13C4.168 18.477 5.754 18 7.5 18s3.332.477 4.5 1.253m0-13C13.168 5.477 14.754 5 16.5 5c1.747 0 3.332.477 4.5 1.253v13C19.832 18.477 18.247 18 16.5 18c-1.746 0-3.332.477-4.5 1.253"/>
                </svg>
                <div style="font-weight: 600; margin-bottom: 4px;">No skills found</div>
                <div style="font-size: 12px; opacity: 0.6;">Skills are markdown instructions that are synced to your projects and available to Claude during sessions.</div>
                <button class="btn btn-primary btn-sm" style="margin-top: 12px;" onclick="app.showSkillModal()">Create your first skill</button>
              </div>`
            : `<div class="card-grid">
                ${filtered.map(skill => `
                    <div class="card ${!skill.enabled ? 'card-disabled' : ''}">
                        <div class="card-header">
                            <div>
                                <div class="card-title">${this.escapeHtml(skill.name)}</div>
                                ${skill.category ? `<span class="skill-badge">${this.escapeHtml(skill.category)}</span>` : ''}
                            </div>
                            <label class="toggle-switch" title="${skill.enabled ? 'Enabled' : 'Disabled'}">
                                <input type="checkbox" ${skill.enabled ? 'checked' : ''}
                                    onchange="app.toggleSkill(${skill.id}, this.checked)">
                                <span class="toggle-slider"></span>
                            </label>
                        </div>
                        <div class="card-body">
                            <pre class="skill-preview">${this.escapeHtml(skill.content.substring(0, 200))}${skill.content.length > 200 ? '...' : ''}</pre>
                        </div>
                        <div class="card-footer-info">
                            ${skill.sync_count > 0 ? `<span class="skill-stat" title="Times synced">Synced ${skill.sync_count}x</span>` : ''}
                        </div>
                        <div class="card-actions">
                            <button class="btn btn-secondary btn-sm" onclick="app.editSkill(${skill.id})">Edit</button>
                            <button class="btn btn-secondary btn-sm" onclick="app.duplicateSkill(${skill.id})">Duplicate</button>
                            <button class="btn btn-secondary btn-sm" onclick="app.showSkillVersions(${skill.id})">History</button>
                            <button class="btn btn-danger btn-sm" onclick="app.deleteSkill(${skill.id})">Delete</button>
                        </div>
                    </div>
                `).join('')}
              </div>`;

        return `
            <div class="skills-toolbar">
                <div class="skills-toolbar-left">
                    <button class="btn btn-primary" onclick="app.showSkillModal()">Add Skill</button>
                    <button class="btn btn-secondary" onclick="app.showAISkillCreator()" title="Generate a skill using AI">Create with AI</button>
                    <button class="btn btn-secondary" onclick="app.syncAllConfig()" title="Sync skills to all projects">Sync Now</button>
                </div>
                <div class="skills-toolbar-right">
                    <input type="text" class="form-input skills-search" placeholder="Search skills..."
                        value="${this.escapeHtml(this._skillSearch || '')}"
                        oninput="app._skillSearch = this.value; app.renderConfig(); app._syncURLState({replace:true})">
                    ${categories.length > 0 ? `
                        <select class="form-select skills-filter" onchange="app._skillFilterCategory = this.value; app.renderConfig(); app._syncURLState({replace:true})">
                            <option value="">All categories</option>
                            ${categories.map(c => `<option value="${this.escapeHtml(c)}" ${filterCategory === c ? 'selected' : ''}>${this.escapeHtml(c)}</option>`).join('')}
                        </select>
                    ` : ''}
                    <select class="form-select skills-filter" onchange="app._skillFilterStatus = this.value; app.renderConfig(); app._syncURLState({replace:true})">
                        <option value="" ${!filterStatus ? 'selected' : ''}>All status</option>
                        <option value="enabled" ${filterStatus === 'enabled' ? 'selected' : ''}>Enabled</option>
                        <option value="disabled" ${filterStatus === 'disabled' ? 'selected' : ''}>Disabled</option>
                    </select>
                    <button class="btn btn-secondary btn-sm" onclick="app.exportSkills()" title="Export all skills as JSON">Export</button>
                    <button class="btn btn-secondary btn-sm" onclick="app.importSkillsDialog()" title="Import skills from JSON">Import</button>
                </div>
            </div>
            ${skillCards}
        `;
    }

    renderMCPsConfig() {
        return `
            <div class="mb-4">
                <button class="btn btn-primary" onclick="app.showMCPModal()">Add MCP Server</button>
            </div>
            <div class="card-grid">
                ${this.mcpServers.map(mcp => `
                    <div class="card">
                        <div class="card-header">
                            <div class="card-title">${this.escapeHtml(mcp.name)}</div>
                            <input type="checkbox" ${mcp.enabled ? 'checked' : ''}
                                onchange="app.toggleMCP(${mcp.id}, this.checked)">
                        </div>
                        <div class="card-body">
                            <code>${this.escapeHtml(mcp.command)}</code>
                        </div>
                        <div class="card-actions">
                            <button class="btn btn-secondary btn-sm" onclick="app.editMCP(${mcp.id})">Edit</button>
                            <button class="btn btn-danger btn-sm" onclick="app.deleteMCP(${mcp.id})">Delete</button>
                        </div>
                    </div>
                `).join('')}
            </div>
        `;
    }

    renderAgentsConfig() {
        const agents = this.agents || [];
        return `
            <div class="mb-4">
                <button class="btn btn-primary" onclick="app.showAgentModal()">Add Agent</button>
            </div>
            <div class="card-grid">
                ${agents.map(agent => `
                    <div class="card">
                        <div class="card-header">
                            <div class="card-title">
                                ${this.escapeHtml(agent.name)}
                                ${agent.is_default ? '<span class="badge badge-info" style="margin-left:6px;font-size:10px;">DEFAULT</span>' : ''}
                            </div>
                            <input type="checkbox" ${agent.enabled ? 'checked' : ''}
                                onchange="app.toggleAgent(${agent.id}, this.checked)" title="Enable/Disable">
                        </div>
                        <div class="card-body" style="font-size:12px;color:var(--color-text-secondary,#999);">
                            ${agent.system_prompt ? '<div style="margin-bottom:4px;"><strong>Prompt:</strong> ' + this.escapeHtml(agent.system_prompt.substring(0, 100)) + (agent.system_prompt.length > 100 ? '...' : '') + '</div>' : '<div style="margin-bottom:4px;color:var(--color-text-tertiary,#666);">No custom prompt</div>'}
                            ${agent.tool_policy ? '<div style="margin-bottom:4px;"><strong>Tool policy:</strong> ' + this._agentToolPolicySummary(agent.tool_policy) + '</div>' : ''}
                            ${agent.project_filter ? '<div><strong>Project filter:</strong> ' + this._agentProjectFilterSummary(agent.project_filter) + '</div>' : ''}
                        </div>
                        <div class="card-actions">
                            <button class="btn btn-secondary btn-sm" onclick="app.editAgent(${agent.id})">Edit</button>
                            ${!agent.is_default ? `<button class="btn btn-danger btn-sm" onclick="app.deleteAgent(${agent.id})">Delete</button>` : ''}
                        </div>
                    </div>
                `).join('')}
            </div>
        `;
    }

    _agentToolPolicySummary(policyJSON) {
        try {
            const p = JSON.parse(policyJSON);
            if (p.allowed && p.allowed.length) return `Allow ${p.allowed.length} tool(s)`;
            if (p.denied && p.denied.length) return `Deny ${p.denied.length} tool(s)`;
        } catch {}
        return 'Custom';
    }

    _agentProjectFilterSummary(filterJSON) {
        try {
            const f = JSON.parse(filterJSON);
            const parts = [];
            if (f.project_ids && f.project_ids.length) parts.push(`${f.project_ids.length} project(s)`);
            if (f.tag_ids && f.tag_ids.length) parts.push(`${f.tag_ids.length} tag(s)`);
            return parts.join(', ') || 'All';
        } catch {}
        return 'Custom';
    }

    async showAgentModal(agent = null) {
        const isEdit = !!agent;
        const isDefault = agent && agent.is_default;

        // Load available tools and projects for the form
        let tools = [];
        try { tools = await this.api('GET', '/config/mcp-tools?context=chat'); } catch {}
        let projects = this.projects || [];
        let tags = [];
        try { tags = await this.api('GET', '/tags'); } catch {}

        // Parse existing policy/filter
        let policyMode = 'all';
        let selectedTools = [];
        if (agent && agent.tool_policy) {
            try {
                const p = JSON.parse(agent.tool_policy);
                if (p.allowed && p.allowed.length) { policyMode = 'allowed'; selectedTools = p.allowed; }
                else if (p.denied && p.denied.length) { policyMode = 'denied'; selectedTools = p.denied; }
            } catch {}
        }

        let filterProjectIds = [];
        let filterTagIds = [];
        if (agent && agent.project_filter) {
            try {
                const f = JSON.parse(agent.project_filter);
                filterProjectIds = f.project_ids || [];
                filterTagIds = f.tag_ids || [];
            } catch {}
        }

        const html = `
            <div class="modal-content" style="max-width:560px;">
                <h3>${isEdit ? 'Edit' : 'Create'} Agent</h3>
                <div class="form-group">
                    <label>Name</label>
                    <input type="text" id="agent-name" class="form-input" value="${this.escapeHtml(agent?.name || '')}" ${isDefault ? 'disabled' : ''}>
                </div>
                <div class="form-group">
                    <label>System Prompt</label>
                    <textarea id="agent-system-prompt" class="form-input" rows="5" placeholder="Extra instructions for this agent...">${this.escapeHtml(agent?.system_prompt || '')}</textarea>
                </div>
                <div class="form-group">
                    <label>Tool Policy</label>
                    <div style="display:flex;gap:8px;margin-bottom:8px;">
                        <label style="font-size:12px;cursor:pointer;"><input type="radio" name="agent-tool-mode" value="all" ${policyMode === 'all' ? 'checked' : ''} onchange="document.getElementById('agent-tools-list').style.display=this.value==='all'?'none':'block'"> All tools</label>
                        <label style="font-size:12px;cursor:pointer;"><input type="radio" name="agent-tool-mode" value="allowed" ${policyMode === 'allowed' ? 'checked' : ''} onchange="document.getElementById('agent-tools-list').style.display='block'"> Allow only</label>
                        <label style="font-size:12px;cursor:pointer;"><input type="radio" name="agent-tool-mode" value="denied" ${policyMode === 'denied' ? 'checked' : ''} onchange="document.getElementById('agent-tools-list').style.display='block'"> Deny</label>
                    </div>
                    <div id="agent-tools-list" style="display:${policyMode === 'all' ? 'none' : 'block'};max-height:160px;overflow-y:auto;border:1px solid var(--color-border,#30363d);border-radius:6px;padding:6px;">
                        ${tools.map(t => `
                            <label style="display:block;font-size:11px;padding:2px 4px;cursor:pointer;">
                                <input type="checkbox" class="agent-tool-cb" value="${this.escapeHtml(t.name)}" ${selectedTools.includes(t.name) ? 'checked' : ''}>
                                ${this.escapeHtml(t.name)}
                            </label>
                        `).join('')}
                    </div>
                </div>
                <div class="form-group">
                    <label>Project Filter</label>
                    <div style="max-height:140px;overflow-y:auto;border:1px solid var(--color-border,#30363d);border-radius:6px;padding:6px;">
                        <div style="font-size:11px;font-weight:600;margin-bottom:4px;">Projects</div>
                        ${projects.map(p => `
                            <label style="display:block;font-size:11px;padding:2px 4px;cursor:pointer;">
                                <input type="checkbox" class="agent-project-cb" value="${p.id}" ${filterProjectIds.includes(p.id) ? 'checked' : ''}>
                                ${this.escapeHtml(p.name)}
                            </label>
                        `).join('')}
                        ${tags.length ? `
                            <div style="font-size:11px;font-weight:600;margin:8px 0 4px;">Tags</div>
                            ${tags.map(t => `
                                <label style="display:block;font-size:11px;padding:2px 4px;cursor:pointer;">
                                    <input type="checkbox" class="agent-tag-cb" value="${t.id}" ${filterTagIds.includes(t.id) ? 'checked' : ''}>
                                    <span style="display:inline-block;width:8px;height:8px;border-radius:50%;background:${SafeHTML.color(t.color, '#666666')};margin-right:4px;"></span>
                                    ${this.escapeHtml(t.name)}
                                </label>
                            `).join('')}
                        ` : ''}
                    </div>
                    <div style="font-size:10px;color:var(--color-text-tertiary,#666);margin-top:4px;">Leave all unchecked for access to all projects.</div>
                </div>
                <div class="form-group" style="display:flex;align-items:center;gap:8px;">
                    <label style="margin:0;">Enabled</label>
                    <input type="checkbox" id="agent-enabled" ${agent ? (agent.enabled ? 'checked' : '') : 'checked'}>
                </div>
                <div class="modal-actions">
                    <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
                    <button class="btn btn-primary" onclick="app.saveAgent(${agent ? agent.id : 'null'})">${isEdit ? 'Save' : 'Create'}</button>
                </div>
            </div>
        `;
        this.showModal(html);
    }

    async editAgent(id) {
        const agent = this.agents.find(a => a.id === id);
        if (agent) this.showAgentModal(agent);
    }

    async saveAgent(id) {
        const name = document.getElementById('agent-name').value.trim();
        const systemPrompt = document.getElementById('agent-system-prompt').value;
        const enabled = document.getElementById('agent-enabled').checked;

        if (!name) {
            this.showToast('Error', 'Agent name is required', 'error');
            return;
        }

        // Build tool policy
        const toolMode = document.querySelector('input[name="agent-tool-mode"]:checked')?.value || 'all';
        let toolPolicy = '';
        if (toolMode !== 'all') {
            const checked = Array.from(document.querySelectorAll('.agent-tool-cb:checked')).map(cb => cb.value);
            if (checked.length) {
                toolPolicy = JSON.stringify({ [toolMode]: checked });
            }
        }

        // Build project filter
        const projectIds = Array.from(document.querySelectorAll('.agent-project-cb:checked')).map(cb => parseInt(cb.value));
        const tagIds = Array.from(document.querySelectorAll('.agent-tag-cb:checked')).map(cb => parseInt(cb.value));
        let projectFilter = '';
        if (projectIds.length || tagIds.length) {
            const filter = {};
            if (projectIds.length) filter.project_ids = projectIds;
            if (tagIds.length) filter.tag_ids = tagIds;
            projectFilter = JSON.stringify(filter);
        }

        const body = { name, system_prompt: systemPrompt, tool_policy: toolPolicy, project_filter: projectFilter, enabled };

        try {
            if (id) {
                await this.api('PUT', `/config/agents/${id}`, body);
            } else {
                await this.api('POST', '/config/agents', body);
            }
            this.hideModal();
            await this.loadConfig();
            this.showToast('Success', `Agent ${id ? 'updated' : 'created'}`, 'success');
        } catch (err) {
            this._showApiError(err);
        }
    }

    async toggleAgent(id, enabled) {
        const agent = this.agents.find(a => a.id === id);
        if (!agent) return;
        try {
            await this.api('PUT', `/config/agents/${id}`, { ...agent, enabled });
            agent.enabled = enabled;
        } catch (err) {
            this._showApiError(err);
            this.renderConfig();
        }
    }

    async deleteAgent(id) {
        if (!confirm('Delete this agent?')) return;
        try {
            await this.api('DELETE', `/config/agents/${id}`);
            await this.loadConfig();
            this.showToast('Success', 'Agent deleted', 'success');
        } catch (err) {
            this._showApiError(err);
        }
    }

    renderSettingsConfig() {
        const nm = window.notificationManager;
        const pushSupported = nm && nm.isSupported();
        const pushSubscribed = nm && nm.isSubscribed();
        const pushPermission = nm ? nm.permission : 'default';
        const pushOptedOut = nm && nm.isOptedOut && nm.isOptedOut();

        let pushStatusText = '';
        let pushBtnText = '';
        let pushBtnClass = '';
        let pushBtnAction = '';

        if (!pushSupported) {
            pushStatusText = 'Push notifications are not supported on this browser.';
        } else if (pushPermission === 'denied') {
            pushStatusText = 'Notifications blocked by the browser. Unblock in your browser/OS settings.';
        } else if (pushOptedOut) {
            pushStatusText = 'Push notifications disabled by you.';
            pushBtnText = 'Enable Push Notifications';
            pushBtnClass = 'btn btn-primary btn-sm';
            pushBtnAction = 'app.togglePushNotifications(true)';
        } else if (pushSubscribed) {
            pushStatusText = 'Push notifications are enabled.';
            pushBtnText = 'Disable Push Notifications';
            pushBtnClass = 'btn btn-danger btn-sm';
            pushBtnAction = 'app.togglePushNotifications(false)';
        } else {
            pushStatusText = 'Push notifications are disabled. Enable them to receive alerts when the screen is off.';
            pushBtnText = 'Enable Push Notifications';
            pushBtnClass = 'btn btn-primary btn-sm';
            pushBtnAction = 'app.togglePushNotifications(true)';
        }

        // Build theme picker
        const themes = window.openPoetTheme ? window.openPoetTheme.THEMES : {};
        const currentTheme = window.openPoetTheme ? window.openPoetTheme.getCurrentThemeId() : 'tokyonight';
        let themeSwatches = '';
        for (const [id, theme] of Object.entries(themes)) {
            const active = id === currentTheme ? ' active' : '';
            themeSwatches += `
                <button class="theme-swatch${active}" data-theme="${id}" onclick="window.openPoetTheme.applyTheme('${id}')" title="${theme.name}">
                    <div class="theme-swatch-preview">
                        <div class="swatch-bar" style="background:${theme.preview[0]}"></div>
                        <div class="swatch-bar" style="background:${theme.preview[1]}"></div>
                        <div class="swatch-bar" style="background:${theme.preview[2]}"></div>
                    </div>
                    <span class="theme-swatch-label">${theme.name}</span>
                </button>`;
        }

        const html = `
            <div class="card" style="margin-bottom: 16px;">
                <div class="card-header">
                    <div class="card-title">Remote Access</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--color-text-secondary, #999); font-size: 13px;">
                        Access OpenPoet from your phone or other devices remotely.
                    </p>
                    <div style="display: flex; align-items: center; gap: 8px; margin-bottom: 12px;">
                        <span id="tunnel-status-dot" style="width: 10px; height: 10px; border-radius: 50%; background: #484f58; flex-shrink: 0;"></span>
                        <span id="tunnel-status-text" style="font-size: 13px; flex: 1;">Checking...</span>
                        <button class="btn btn-sm" id="tunnel-toggle-btn" onclick="app.toggleTunnel()">Enable</button>
                    </div>
                    <div id="tunnel-url-display" style="display: none; margin-bottom: 10px; padding: 10px 12px; background: var(--color-bg-tertiary, #0d1117); border: 1px solid var(--color-border, #30363d); border-radius: 8px; font-family: monospace; font-size: 12px; word-break: break-all; user-select: all; cursor: pointer;" onclick="navigator.clipboard.writeText(this.textContent).then(() => app.showToast('Copied', 'URL copied to clipboard', 'success'))" title="Click to copy"></div>
                    <div id="tunnel-usage-display" style="display: none; margin-bottom: 12px; padding: 6px 10px; font-size: 11px; color: var(--color-text-secondary, #999); background: var(--color-bg-tertiary, #0d1117); border-radius: 6px;"></div>
                    <div id="tunnel-pairing-section" style="display: none; border-top: 1px solid var(--color-border, #30363d); padding-top: 12px;">
                        <button class="btn btn-sm" id="pair-start-btn" onclick="app.showPairForm()" title="Pair a new remote device" style="width: 100%; padding: 10px;">Pair New Device</button>
                        <div id="tunnel-pair-form" style="display: none; margin-top: 12px;">
                            <div id="tunnel-pair-link" style="margin-bottom: 14px;">
                                <div style="font-size: 12px; color: var(--color-text-secondary, #999); margin-bottom: 6px;"><strong>Step 1</strong> — Send this link to the device you want to pair:</div>
                                <div style="display: flex; gap: 6px; align-items: center;">
                                    <div id="tunnel-pair-url" style="flex: 1; padding: 8px 10px; background: var(--color-bg-tertiary); border: 1px solid var(--color-border); border-radius: 6px; font-family: monospace; font-size: 11px; word-break: break-all; user-select: all;"></div>
                                    <button class="btn btn-sm" onclick="navigator.clipboard.writeText(document.getElementById('tunnel-pair-url').textContent).then(() => app.showToast('Copied', 'Pairing link copied', 'success'))" title="Copy pairing link" style="padding: 8px 10px; flex-shrink: 0;">Copy</button>
                                </div>
                            </div>
                            <div style="font-size: 12px; color: var(--color-text-secondary, #999); margin-bottom: 8px;"><strong>Step 2</strong> — Type the 6-digit code displayed on that device:</div>
                            <div style="display: flex; gap: 6px; justify-content: center; margin-bottom: 10px;" id="pair-code-inputs"></div>
                            <button class="btn btn-sm" id="pair-confirm-btn" onclick="app.confirmPairing()" disabled style="width: 100%; padding: 10px;">Approve Pairing</button>
                        </div>
                    </div>
                    <div id="tunnel-devices-section" style="display: none; border-top: 1px solid var(--color-border, #30363d); padding-top: 12px; margin-top: 12px;">
                        <div style="font-size: 13px; font-weight: 600; margin-bottom: 8px;">Paired Devices</div>
                        <div id="tunnel-devices-list"></div>
                    </div>
                    <div id="tunnel-relay-info" style="margin-top: 12px; font-size: 11px; color: var(--color-text-secondary, #999);">
                        Relay: <span id="tunnel-relay-url-display" style="font-family: monospace;"></span>
                    </div>
                </div>
            </div>
            <div class="card" style="margin-bottom: 16px;" id="dq-app-card">
                <div class="card-header">
                    <div class="card-title">DeciQueue App</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--color-text-secondary, #999); font-size: 13px;">
                        Answer decision cards in the DeciQueue Android app. In the app, tap New connection and copy the link it shows. Paste it here (it works once, for 10 minutes).
                    </p>
                    <form onsubmit="event.preventDefault(); app.connectDeciQueue();" style="display: flex; gap: 6px;">
                        <input id="deciqueue-link" type="url" inputmode="url" autocomplete="off" autocapitalize="off" spellcheck="false" placeholder="https://…/c/…#k=…&amp;p=…" aria-label="Connection link copied from the DeciQueue app" style="flex: 1; min-width: 0; padding: 10px; font-family: monospace; font-size: 14px; background: var(--color-bg-tertiary); border: 1px solid var(--color-border); border-radius: 6px; color: inherit;">
                        <button class="btn btn-sm btn-primary" id="deciqueue-connect-btn" type="submit" title="Connect the app that created this link" style="padding: 10px 14px; flex-shrink: 0;">Connect</button>
                    </form>
                    <div id="deciqueue-connect-result" style="display: none; margin-top: 8px; font-size: 13px;"></div>
                    <div style="border-top: 1px solid var(--color-border, #30363d); padding-top: 12px; margin-top: 12px;">
                        <div style="font-size: 13px; font-weight: 600; margin-bottom: 8px;">Connected Apps</div>
                        <div id="deciqueue-connections-list"><div style="font-size: 12px; color: var(--text-secondary, #999);">Loading...</div></div>
                    </div>
                    <div style="border-top: 1px solid var(--color-border, #30363d); padding-top: 12px; margin-top: 12px;">
                        <div style="font-size: 13px; font-weight: 600; margin-bottom: 4px;">Agent names</div>
                        <div style="font-size: 12px; color: var(--text-secondary, #999); margin-bottom: 8px;">How each card names the agent that asks ("Ana pergunta"). Filled in the first time an agent asks; edit to fix it.</div>
                        <div id="decision-agent-names-list"><div style="font-size: 12px; color: var(--text-secondary, #999);">Loading...</div></div>
                    </div>
                </div>
            </div>
            <div class="card" style="margin-bottom: 16px;">
                <div class="card-header">
                    <div class="card-title">Theme</div>
                </div>
                <div class="card-body">
                    <div class="theme-picker">
                        ${themeSwatches}
                    </div>
                </div>
            </div>
            ${this._renderSessionDefaultsCard()}
            <div class="card" style="margin-bottom: 16px;">
                <div class="card-header">
                    <div class="card-title">Project Creation</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--color-text-secondary, #999); font-size: 13px;">
                        Container directory for projects created by OpenPoet. New projects get their own folder inside this path. Leave empty to disable folder creation.
                    </p>
                    <div class="form-group">
                        <label class="form-label">Projects root directory</label>
                        <div style="display: flex; gap: 6px;">
                            <input type="text" class="form-input" id="projects-root-path" placeholder="/home/user/projects" style="flex: 1;">
                            <button class="btn btn-sm" onclick="app.browseProjectsRoot()" title="Browse for a directory" style="flex-shrink: 0;">Browse</button>
                        </div>
                        <small id="projects-root-hint" style="display: block; margin-top: 6px; font-size: 12px; color: var(--color-text-secondary, #999);"></small>
                    </div>
                    <button class="btn btn-sm btn-primary" onclick="app.saveProjectsRootPath()">Save</button>
                </div>
            </div>
            <div class="card" style="margin-bottom: 16px;">
                <div class="card-header">
                    <div class="card-title">Public Address</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--color-text-secondary, #999); font-size: 13px;">
                        The address this OpenPoet instance is reached at from other devices. Links that agents hand out (artifacts, Docs, sessions, tasks) are built on it. Leave empty if the instance is only used on this machine.
                    </p>
                    <div class="form-group">
                        <label class="form-label" for="public-base-url">Public base URL</label>
                        <input type="url" class="form-input" id="public-base-url" placeholder="https://openpoet.example.com" inputmode="url" autocapitalize="off" autocomplete="off" spellcheck="false">
                        <small id="public-base-url-hint" style="display: block; margin-top: 6px; font-size: 12px; color: var(--color-text-secondary, #999);"></small>
                    </div>
                    <button class="btn btn-sm btn-primary" onclick="withLoading(this, () => app.savePublicBaseURL())">Save</button>
                </div>
            </div>
            <div class="card" style="margin-bottom: 16px;">
                <div class="card-header">
                    <div class="card-title">Push Notifications</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--text-secondary, #999); font-size: 13px;">
                        Receive push notifications for permission requests, plan approvals, and questions even when the app is in the background or the screen is off.
                    </p>
                    <div id="push-status" style="margin-bottom: 12px; font-size: 13px;">
                        ${pushStatusText}
                    </div>
                    ${pushBtnText ? `<button class="${pushBtnClass}" onclick="${pushBtnAction}">${pushBtnText}</button>` : ''}
                </div>
            </div>
            <div class="card" style="margin-bottom: 16px;">
                <div class="card-header">
                    <div class="card-title">Task Auto-Evaluation</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--text-secondary, #999); font-size: 13px;">
                        When enabled, the AI assistant automatically evaluates sessions on start, end, prompt submit, and plan acceptance to suggest task actions (create, link, update, complete).
                    </p>
                    <label style="display: flex; align-items: center; gap: 8px; cursor: pointer;">
                        <input type="checkbox" id="task-auto-eval" onchange="app.saveTaskAutoEval(this.checked)">
                        <span style="font-size: 13px;">Enable automatic task evaluation</span>
                    </label>
                </div>
            </div>
            <div class="card" style="margin-bottom: 16px;">
                <div class="card-header">
                    <div class="card-title">Task Auto-Update</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--text-secondary, #999); font-size: 13px;">
                        When enabled, automatically applies task status changes detected from session output (e.g., marks task as done when session completes successfully). Requires Auto-Evaluation to be enabled.
                    </p>
                    <label style="display: flex; align-items: center; gap: 8px; cursor: pointer;">
                        <input type="checkbox" id="task-auto-update" onchange="app.saveTaskAutoUpdate(this.checked)">
                        <span style="font-size: 13px;">Enable automatic task updates</span>
                    </label>
                </div>
            </div>
            <div class="card" style="margin-bottom: 16px;">
                <div class="card-header">
                    <div class="card-title">Task Verification Auto-Approval</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--text-secondary, #999); font-size: 13px;">
                        When enabled, tasks skip the manual verification queue and go directly to Done when they would enter Awaiting Approval. Project settings can override this default.
                    </p>
                    <p style="margin-bottom: 12px; color: var(--text-secondary, #999); font-size: 12px;">
                        This only affects future transitions. Tasks already awaiting approval remain unchanged.
                    </p>
                    <label style="display: flex; align-items: center; gap: 8px; cursor: pointer;">
                        <input type="checkbox" id="task-auto-approve-verification" onchange="app.saveTaskAutoApproveVerification(this.checked)">
                        <span style="font-size: 13px;">Automatically approve task verification</span>
                    </label>
                </div>
            </div>
            <div class="card">
                <div class="card-header">
                    <div class="card-title">Voice Transcription</div>
                </div>
                <div class="card-body">
                    <div class="form-group">
                        <label class="form-label">Provider</label>
                        <select class="form-input" id="whisper-provider" onchange="app.updateWhisperModels()">
                            <option value="openai">OpenAI</option>
                            <option value="groq">Groq (Faster)</option>
                        </select>
                    </div>
                    <div class="form-group">
                        <label class="form-label">Model</label>
                        <select class="form-input" id="whisper-model"></select>
                    </div>
                    <div class="form-group">
                        <label class="form-label">OpenAI API Key</label>
                        <input type="password" class="form-input" id="openai-key" placeholder="sk-...">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Groq API Key</label>
                        <input type="password" class="form-input" id="groq-key" placeholder="gsk_...">
                    </div>
                    <button class="btn btn-primary btn-sm" onclick="app.saveWhisperSettings()">Save</button>
                </div>
            </div>
            <div class="card" style="margin-top: 16px;">
                <div class="card-header">
                    <div class="card-title">Application Updates</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--text-secondary, #999); font-size: 13px;">
                        OpenPoet automatically checks for new releases and notifies you when one is available.
                    </p>
                    <div id="update-status-area" style="margin-bottom: 12px; font-size: 13px; color: var(--color-text-secondary, #999);">
                        Current version: ${this.escapeHtml(this.appVersion || 'unknown')}
                    </div>
                    <div style="display: flex; gap: 8px; align-items: center;">
                        <button class="btn btn-primary btn-sm" onclick="app.checkForBinaryUpdate()">Check for Updates</button>
                        <button class="btn btn-sm" id="apply-update-btn" style="display:none;" onclick="app.applyBinaryUpdate()">Apply Update</button>
                    </div>
                </div>
            </div>
            <div class="card" style="margin-top: 16px;">
                <div class="card-header">
                    <div class="card-title">MCP HTTP Endpoint</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--text-secondary, #999); font-size: 13px;">
                        Expose OpenPoet tools over HTTP for external AI systems (e.g. OpenClaw). Restart required after enabling.
                    </p>
                    <div class="form-checkbox" style="margin-bottom: 12px;">
                        <input type="checkbox" id="mcp-http-enabled">
                        <label>Enable MCP HTTP endpoint (/mcp)</label>
                    </div>
                    <div style="margin-bottom: 12px;">
                        <label class="form-label">API Key (for remote access)</label>
                        <div style="display: flex; gap: 8px; align-items: center;">
                            <span id="mcp-api-key-status" style="font-size: 12px; color: var(--color-text-muted);">Checking...</span>
                            <button class="btn btn-primary btn-sm" onclick="app.generateMCPAPIKey()">Generate</button>
                            <button class="btn btn-danger btn-sm" onclick="app.revokeMCPAPIKey()">Revoke</button>
                        </div>
                    </div>
                    <button class="btn btn-primary btn-sm" onclick="withLoading(this, () => app.saveMCPHTTPSettings())">Save</button>
                </div>
            </div>
            <div class="card" style="margin-top: 16px;">
                <div class="card-header">
                    <div class="card-title">Automation Clients</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--text-secondary, #999); font-size: 13px;">
                        Programs that use OpenPoet through the automation API, and what each one may do. A change applies to the client's next request: no new token and no restart.
                    </p>
                    <div id="automation-clients-list" class="ac-list"><div class="ac-muted">Loading...</div></div>
                </div>
            </div>
            <div class="card" style="margin-top: 16px;">
                <div class="card-header">
                    <div class="card-title">Tool Policies</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--text-secondary, #999); font-size: 13px;">
                        Control which OpenPoet tools are available in each context. Uncheck tools to deny them.
                    </p>
                    <div id="tp-contexts" style="display: flex; flex-direction: column; gap: 8px;"></div>
                    <button class="btn btn-primary btn-sm" style="margin-top: 12px;" onclick="app.saveToolPolicies()">Save</button>
                </div>
            </div>
        `;

        // Populate settings after render
        setTimeout(() => {
            const sessionDefaults = document.getElementById('session-defaults-form');
            this.initModelPickers(sessionDefaults);
            this.initEffortSelects(sessionDefaults);
            if (this.settings) {
                const autoEvalCheckbox = document.getElementById('task-auto-eval');
                if (autoEvalCheckbox) {
                    autoEvalCheckbox.checked = this.settings.task_auto_eval_enabled === 'true';
                }
                const autoUpdateCheckbox = document.getElementById('task-auto-update');
                if (autoUpdateCheckbox) {
                    autoUpdateCheckbox.checked = this.settings.task_auto_update_enabled === 'true';
                }
                const autoApproveVerificationCheckbox = document.getElementById('task-auto-approve-verification');
                if (autoApproveVerificationCheckbox) {
                    autoApproveVerificationCheckbox.checked = this.settings.task_auto_approve_verification_enabled === 'true';
                }
                const projectsRootInput = document.getElementById('projects-root-path');
                if (projectsRootInput) {
                    projectsRootInput.value = this.settings.projects_root_path || '';
                }
                const publicBaseInput = document.getElementById('public-base-url');
                if (publicBaseInput) {
                    publicBaseInput.value = this.settings.public_base_url || '';
                    this._renderPublicBaseURLHint();
                }
                const providerSelect = document.getElementById('whisper-provider');
                if (providerSelect && this.settings.whisper_provider) {
                    providerSelect.value = this.settings.whisper_provider;
                }
                this.updateWhisperModels();
                const mcpHttpCheckbox = document.getElementById('mcp-http-enabled');
                if (mcpHttpCheckbox) {
                    mcpHttpCheckbox.checked = this.settings.mcp_http_enabled === 'true';
                }

                // Show API key previews
                const apiKeyFields = [
                    { id: 'openai-key', setting: 'openai_api_key_preview' },
                    { id: 'groq-key', setting: 'groq_api_key_preview' },
                ];
                for (const field of apiKeyFields) {
                    const input = document.getElementById(field.id);
                    const preview = this.settings[field.setting];
                    if (input && preview) {
                        input.placeholder = preview;
                        const existing = input.parentNode.querySelector('.api-key-set');
                        if (!existing) {
                            const indicator = document.createElement('small');
                            indicator.className = 'api-key-set';
                            indicator.textContent = `Key configured: ${preview}`;
                            indicator.style.cssText = 'display:block;margin-top:4px;font-size:12px;color:var(--color-success, #4caf50);';
                            input.parentNode.appendChild(indicator);
                        }
                    }
                }
            }
            // Relay URL display is populated by loadTunnelStatus()

            this.loadTunnelStatus();
            this.loadMCPAPIKeyStatus();
            this.loadToolPolicies();
        }, 0);

        return html;
    }

    async togglePushNotifications(enable) {
        const nm = window.notificationManager;
        if (!nm) return;

        if (enable) {
            const granted = await nm.requestPermission();
            if (!granted) {
                this.showToast('Warning', 'Notification permission was denied. Check your browser settings.', 'warning');
            }
        } else {
            await nm.unsubscribe();
        }

        // Re-render settings to update the button state
        this.renderConfig();
    }

    // Modals
    showModal(title, content, actions = '') {
        const overlay = document.getElementById('modal-overlay');
        const container = document.getElementById('modal-container');

        container.innerHTML = `
            <div class="modal-header">
                <h3 class="modal-title">${title}</h3>
                <button class="btn-icon" onclick="app.hideModal()" title="Close">
                    <svg width="20" height="20" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                        <line x1="18" y1="6" x2="6" y2="18"></line>
                        <line x1="6" y1="6" x2="18" y2="18"></line>
                    </svg>
                </button>
            </div>
            <div class="modal-body">${content}</div>
            ${actions ? `<div class="modal-footer">${actions}</div>` : ''}
        `;

        overlay.classList.remove('hidden');
    }

    hideModal() {
		if (this._openAIOAuthPoll) {
			clearInterval(this._openAIOAuthPoll);
			this._openAIOAuthPoll = null;
		}
        document.getElementById('modal-overlay').classList.add('hidden');
    }

    _parseProjectBackendConfig(raw) {
        if (!raw) return {};
        if (typeof raw === 'object') return raw;
        try {
            const parsed = JSON.parse(raw);
            return parsed && typeof parsed === 'object' ? parsed : {};
        } catch (e) {
            return {};
        }
    }

    _codexOption(value, current, label) {
        return `<option value="${value}" ${current === value ? 'selected' : ''}>${label}</option>`;
    }

    // ── Model picker ─────────────────────────────────────────────────────
    // A filterable combobox over the models the harness CLI itself reports
    // (GET /api/models). Typing filters by name, ID or description. The
    // server refuses a model the catalog does not list (local projects).
    // An empty value means the backend's global default (data-backend).

    _modelPickerHTML(name, value, placeholder, harness, opts = {}) {
        const allowDefault = opts.allowDefault !== false;
        return `
            <div class="model-picker" data-harness="${harness}" data-backend="${opts.backend || ''}" data-allow-default="${allowDefault ? '1' : ''}" data-1m="${opts.oneMillionVariants ? '1' : ''}">
                <div class="model-picker-field">
                    <input type="text" class="form-input model-picker-input" name="${name}"
                        value="${this.escapeHtml(value || '')}" placeholder="${this.escapeHtml(placeholder)}"
                        autocomplete="off" autocapitalize="off" spellcheck="false"
                        role="combobox" aria-autocomplete="list" aria-expanded="false">
                    <button type="button" class="model-picker-refresh" title="Reload model list from the CLI" tabindex="-1">&#8635;</button>
                    <div class="model-picker-list hidden" role="listbox"></div>
                </div>
                <small class="model-picker-hint"></small>
            </div>`;
    }

    // The hint under a model picker when no model is matched. An on-demand
    // catalog (Antigravity) never runs the CLI to render a page: it shows a
    // bundled list until someone presses ↻, which asks agy (it signs in to
    // the user's Google account).
    _catalogStatusHint(catalog) {
        if (catalog?.bundled) {
            const prefix = catalog.error ? `Reload failed: ${catalog.error}. ` : '';
            return `${prefix}Bundled model list — press ↻ to ask agy for your account's list, or type a model ID`;
        }
        return catalog?.error ? `Model list unavailable: ${catalog.error}` : '';
    }

    _loadModelCatalog(harness, refresh = false) {
        this._modelCatalogs = this._modelCatalogs || {};
        if (refresh || !this._modelCatalogs[harness]) {
            this._modelCatalogs[harness] = this.api('GET', `/models?harness=${encodeURIComponent(harness)}${refresh ? '&refresh=1' : ''}`, null, { timeout: 45000 })
                .catch(err => ({ harness, models: [], error: err.message }));
        }
        return this._modelCatalogs[harness];
    }

    // Global default model/effort per backend (settings default_model_<b>,
    // default_effort_<b>): what a session gets when neither the request nor
    // the project names one. Sessions are refused without any.
    _loadRuntimeDefaults(refresh = false) {
        if (refresh || !this._runtimeDefaults) {
            this._runtimeDefaults = this.api('GET', '/config/settings')
                .then(settings => {
                    const out = {};
                    for (const [key, value] of Object.entries(settings || {})) {
                        if (key.startsWith('default_model_') || key.startsWith('default_effort_')) out[key] = value;
                    }
                    return out;
                })
                .catch(() => ({}));
        }
        return this._runtimeDefaults;
    }

    _knownEfforts(harness, catalog) {
        const seen = [];
        for (const m of (catalog?.models || [])) {
            for (const e of (m.efforts || [])) if (!seen.includes(e)) seen.push(e);
        }
        if (seen.length) return seen;
        return harness === 'codex'
            ? ['minimal', 'low', 'medium', 'high', 'xhigh', 'max', 'ultra']
            : ['low', 'medium', 'high', 'xhigh', 'max'];
    }

    // ── Effort select ────────────────────────────────────────────────────
    // Its options follow the model in the paired model picker: the efforts
    // the harness CLI reports for that model, else every level it knows.
    // '' means the backend's global default (or "not set" in Settings).
    _effortSelectHTML(name, value, harness, modelInputName, opts = {}) {
        const allowDefault = opts.allowDefault !== false;
        const current = value ? `<option value="${this.escapeHtml(value)}" selected>${this.escapeHtml(value)}</option>` : '';
        return `
            <select class="form-select effort-select" name="${name}" data-harness="${harness}" data-backend="${opts.backend || harness}"
                data-model-input="${modelInputName}" data-allow-default="${allowDefault ? '1' : ''}" data-empty-label="${this.escapeHtml(opts.emptyLabel || '')}">
                <option value="">${allowDefault ? 'Global default' : this.escapeHtml(opts.emptyLabel || 'Not set')}</option>
                ${current}
            </select>
            <small class="effort-select-hint"></small>`;
    }

    initEffortSelects(root) {
        if (!root) return;
        root.querySelectorAll('.effort-select').forEach(select => this._initEffortSelect(root, select));
    }

    async _initEffortSelect(root, select) {
        const harness = select.dataset.harness;
        const backend = select.dataset.backend;
        const modelInput = root.querySelector(`[name="${select.dataset.modelInput}"]`);
        const hint = select.parentElement.querySelector('.effort-select-hint');
        const [catalog, defaults] = await Promise.all([this._loadModelCatalog(harness), this._loadRuntimeDefaults()]);
        const render = () => {
            const current = select.value;
            const typed = (modelInput?.value || '').trim();
            const modelId = typed || (select.dataset.allowDefault ? (defaults[`default_model_${backend}`] || '') : '');
            const entry = (catalog?.models || []).find(m => m.id === modelId || m.resolved_id === modelId || `${m.id}[1m]` === modelId);
            const efforts = entry?.efforts?.length ? entry.efforts : this._knownEfforts(harness, catalog);
            const options = [];
            if (select.dataset.allowDefault) {
                const globalEffort = defaults[`default_effort_${backend}`];
                options.push(`<option value="">${globalEffort ? `Global default (${this.escapeHtml(globalEffort)})` : 'Global default (not set)'}</option>`);
            } else {
                options.push(`<option value="">${this.escapeHtml(select.dataset.emptyLabel || 'Not set')}</option>`);
            }
            for (const effort of efforts) {
                const note = entry?.default_effort === effort ? ' (model default)' : '';
                options.push(`<option value="${this.escapeHtml(effort)}">${this.escapeHtml(effort)}${note}</option>`);
            }
            if (current && !efforts.includes(current)) {
                options.push(`<option value="${this.escapeHtml(current)}">${this.escapeHtml(current)} — not offered by this model</option>`);
            }
            select.innerHTML = options.join('');
            select.value = current;
            if (hint) {
                hint.classList.toggle('model-picker-hint-warn', !!current && !efforts.includes(current));
                hint.textContent = entry ? `Levels ${entry.label || entry.id} accepts: ${efforts.join(', ')}`
                    : this._catalogStatusHint(catalog);
            }
        };
        render();
        modelInput?.addEventListener('change', render);
        modelInput?.addEventListener('input', render);
    }

    _modelPickerEntries(picker, catalog, defaults = {}) {
        let models = (catalog?.models || []).slice();
        if (picker.dataset['1m']) {
            // Claude Code on OpenAI: offer the 1M-context variant of each model first.
            models = models.flatMap(m => [
                { ...m, id: `${m.id}[1m]`, label: `${m.label} · 1M context` },
                m,
            ]);
        }
        if (picker.dataset.allowDefault) {
            const globalModel = defaults[`default_model_${picker.dataset.backend}`];
            models.unshift({
                id: '',
                label: globalModel ? `Global default (${globalModel})` : 'Global default (not set)',
                description: globalModel ? 'Leave empty to use the global default from Settings' : 'No global default is set: sessions will be refused until one is set in Settings or here',
            });
        }
        return models;
    }

    initModelPickers(root) {
        if (!root) return;
        root.querySelectorAll('.model-picker').forEach(picker => this._initModelPicker(picker));
    }

    _initModelPicker(picker) {
        const input = picker.querySelector('.model-picker-input');
        const list = picker.querySelector('.model-picker-list');
        const hint = picker.querySelector('.model-picker-hint');
        const harness = picker.dataset.harness;
        let entries = [];
        let visible = [];
        let active = -1;
        let catalog = null;
        let defaults = {};

        const updateHint = () => {
            const value = input.value.trim();
            hint.classList.remove('model-picker-hint-warn');
            if (!catalog) { hint.textContent = ''; return; }
            if (!value) {
                const globalModel = picker.dataset.backend ? defaults[`default_model_${picker.dataset.backend}`] : '';
                if (picker.dataset.allowDefault && picker.dataset.backend) {
                    hint.textContent = globalModel ? `Uses the global default: ${globalModel}` : 'No global default set — sessions will be refused until a model is set here or in Settings';
                    hint.classList.toggle('model-picker-hint-warn', !globalModel);
                    return;
                }
                hint.textContent = this._catalogStatusHint(catalog);
                return;
            }
            const match = entries.find(m => m.id === value);
            if (match) {
                hint.textContent = match.resolved_id ? `${match.label} → currently ${match.resolved_id}` : match.label;
            } else if (catalog.bundled) {
                hint.textContent = 'Not in the bundled list — used as typed (press ↻ to load your account\'s list)';
            } else if ((catalog.models || []).length) {
                hint.textContent = 'Not in the list reported by the CLI — saving is refused for local projects';
                hint.classList.add('model-picker-hint-warn');
            } else {
                hint.textContent = this._catalogStatusHint(catalog);
            }
        };

        const close = () => {
            list.classList.add('hidden');
            input.setAttribute('aria-expanded', 'false');
            active = -1;
        };

        const setActive = (index) => {
            active = index;
            list.querySelectorAll('.model-picker-option').forEach((el, i) => {
                el.classList.toggle('active', i === active);
                if (i === active) el.scrollIntoView({ block: 'nearest' });
            });
        };

        const render = () => {
            const terms = input.value.trim().toLowerCase().split(/\s+/).filter(Boolean);
            // When the input holds an exact catalog ID (e.g. just opened), show everything.
            const exact = entries.some(m => m.id && m.id === input.value.trim());
            visible = (terms.length && !exact) ? entries.filter(m => {
                const hay = `${m.id} ${m.resolved_id || ''} ${m.label || ''} ${m.description || ''}`.toLowerCase();
                return terms.every(t => hay.includes(t));
            }) : entries;
            if (!catalog) {
                list.innerHTML = '<div class="model-picker-empty">Loading models…</div>';
            } else if (!visible.length) {
                list.innerHTML = `<div class="model-picker-empty">${entries.length ? 'No match — the typed value will be used as-is' : this.escapeHtml(catalog.error ? `Model list unavailable: ${catalog.error}` : 'No models reported')}</div>`;
            } else {
                list.innerHTML = visible.map((m, i) => `
                    <div class="model-picker-option ${m.id === input.value.trim() ? 'selected' : ''}" role="option" data-index="${i}">
                        <div class="model-picker-option-main">
                            <span class="model-picker-option-label">${this.escapeHtml(m.label || m.id)}${m.is_default ? ' <span class="model-picker-badge">default</span>' : ''}</span>
                            ${m.description ? `<span class="model-picker-option-desc">${this.escapeHtml(m.description)}</span>` : ''}
                        </div>
                        <code class="model-picker-option-id">${m.id ? this.escapeHtml(m.id) : '—'}${m.resolved_id ? `<span class="model-picker-option-resolved">→ ${this.escapeHtml(m.resolved_id)}</span>` : ''}</code>
                    </div>`).join('');
            }
            active = -1;
        };

        const open = () => {
            render();
            list.classList.remove('hidden');
            input.setAttribute('aria-expanded', 'true');
        };

        const choose = (m) => {
            input.value = m.id;
            close();
            updateHint();
            input.dispatchEvent(new Event('change', { bubbles: true }));
        };

        const load = async (refresh = false) => {
            catalog = null;
            if (!list.classList.contains('hidden')) render();
            [catalog, defaults] = await Promise.all([
                this._loadModelCatalog(harness, refresh),
                picker.dataset.backend ? this._loadRuntimeDefaults() : Promise.resolve({}),
            ]);
            entries = this._modelPickerEntries(picker, catalog, defaults);
            if (!list.classList.contains('hidden')) render();
            updateHint();
        };

        input.addEventListener('focus', open);
        input.addEventListener('click', () => { if (list.classList.contains('hidden')) open(); });
        input.addEventListener('input', () => { open(); updateHint(); });
        input.addEventListener('blur', () => setTimeout(close, 150));
        input.addEventListener('keydown', (e) => {
            if (e.key === 'ArrowDown' || e.key === 'ArrowUp') {
                e.preventDefault();
                if (list.classList.contains('hidden')) open();
                if (!visible.length) return;
                const delta = e.key === 'ArrowDown' ? 1 : -1;
                setActive((active + delta + visible.length) % visible.length);
            } else if (e.key === 'Enter') {
                if (!list.classList.contains('hidden') && active >= 0 && visible[active]) {
                    e.preventDefault();
                    choose(visible[active]);
                }
            } else if (e.key === 'Escape') {
                if (!list.classList.contains('hidden')) {
                    e.preventDefault();
                    e.stopPropagation();
                    close();
                }
            }
        });
        // mousedown keeps focus in the input so blur does not close the list first.
        list.addEventListener('mousedown', (e) => e.preventDefault());
        list.addEventListener('click', (e) => {
            const el = e.target.closest('.model-picker-option');
            if (el && visible[Number(el.dataset.index)]) choose(visible[Number(el.dataset.index)]);
        });
        const refreshBtn = picker.querySelector('.model-picker-refresh');
        refreshBtn.addEventListener('mousedown', (e) => e.preventDefault());
        refreshBtn.addEventListener('click', () => { load(true); input.focus(); });

        load();
    }

    _renderClaudeBackendConfig(config = {}, visible = false) {
        const provider = ['openai', 'openai_oauth'].includes(config.provider) ? 'openai_oauth' : 'anthropic';
        const profileId = Number(config.provider_config_id) || 0;
        const profiles = (this.aiConfigs || []).filter(item => item.provider_type === 'openai_oauth');
        const profileOptions = profiles.map(item => `
            <option value="${item.id}" ${item.id === profileId ? 'selected' : ''}>
                ${this.escapeHtml(item.name)}${item.api_key_preview ? ' — connected' : ' — authentication required'}
            </option>`).join('');
        return `
            <div id="claude-backend-config" class="backend-config-panel ${visible ? '' : 'hidden'}">
                <div class="backend-config-header">
                    <div>
                        <div class="backend-config-title">Claude Code Provider</div>
                        <div class="backend-config-subtitle">Keep the Claude Code harness and choose which model provider serves it.</div>
                    </div>
                </div>
                <div class="backend-config-grid">
                    <div class="form-group">
                        <label class="form-label">Provider</label>
                        <select class="form-select" name="claude_provider" onchange="app.onClaudeProviderChange()">
                            ${this._codexOption('anthropic', provider, 'Anthropic (Claude account)')}
                            ${this._codexOption('openai_oauth', provider, 'OpenAI ChatGPT OAuth')}
                        </select>
                    </div>
                    <div class="form-group" id="claude-anthropic-model-group">
                        <label class="form-label">Model</label>
                        ${this._modelPickerHTML('claude_anthropic_model', provider === 'anthropic' ? config.model : '', 'Global default', 'claude_code', { backend: 'claude_code' })}
                    </div>
                    <div class="form-group" id="claude-anthropic-effort-group">
                        <label class="form-label">Effort</label>
                        ${this._effortSelectHTML('claude_anthropic_effort', provider === 'anthropic' ? (config.reasoning_effort || '') : '', 'claude_code', 'claude_anthropic_model', { backend: 'claude_code' })}
                    </div>
                    <div class="form-group hidden" id="claude-openai-profile-group">
                        <label class="form-label">OpenAI OAuth Profile</label>
                        <select class="form-select" name="claude_openai_profile_id">
                            <option value="">Select a profile</option>
                            ${profileOptions}
                        </select>
                        ${profiles.length === 0 ? '<small style="color:var(--color-warning)">Create and connect an OpenAI OAuth profile under Settings → AI Providers first.</small>' : ''}
                    </div>
                    <div class="form-group hidden" id="claude-openai-model-group">
                        <label class="form-label">OpenAI Model</label>
                        ${this._modelPickerHTML('claude_openai_model', provider === 'openai_oauth' ? config.model : '', 'e.g. gpt-5.6-sol[1m]', 'codex', { oneMillionVariants: true, allowDefault: false })}
                    </div>
                    <div class="form-group hidden" id="claude-openai-effort-group">
                        <label class="form-label">Effort</label>
                        ${this._effortSelectHTML('claude_openai_effort', provider === 'openai_oauth' ? (config.reasoning_effort || '') : '', 'codex', 'claude_openai_model', { backend: 'claude_code' })}
                    </div>
                    <div class="form-group hidden" id="claude-openai-small-model-group">
                        <label class="form-label">Small/Fast Model</label>
                        <input type="text" class="form-input" name="claude_openai_small_model"
                            value="${this.escapeHtml(config.small_model || '')}"
                            placeholder="Defaults to the main model">
                    </div>
                    <div class="form-group hidden" id="claude-openai-local-note">
                        <small style="color:var(--color-text-secondary)">For remote projects, OpenPoet uses a session-scoped SSH tunnel; the OAuth credential stays on the OpenPoet host.</small>
                    </div>
                </div>
            </div>`;
    }

    _renderCodexBackendConfig(config = {}, visible = false) {
        const runtime = config.runtime || 'app-server';
        const effort = config.reasoning_effort || '';
        const approvalPolicy = config.approval_policy || 'on-request';
        const sandboxMode = config.sandbox_mode || 'workspace-write';
        return `
            <div id="codex-backend-config" class="backend-config-panel ${visible ? '' : 'hidden'}">
                <div class="backend-config-header">
                    <div>
                        <div class="backend-config-title">Codex Settings</div>
                        <div class="backend-config-subtitle">OpenPoet mode uses terminal plus app modals; native TUI keeps Codex prompts inside the terminal.</div>
                    </div>
                </div>
                <div class="backend-config-grid">
                    <div class="form-group">
                        <label class="form-label">Runtime</label>
                        <select class="form-select" name="codex_runtime">
                            ${this._codexOption('app-server', runtime, 'OpenPoet Terminal + Modals')}
                            ${this._codexOption('tui', runtime, 'Native Codex TUI')}
                        </select>
                    </div>
                    <div class="form-group">
                        <label class="form-label">Codex Binary</label>
                        <input type="text" class="form-input" name="codex_binary_path" value="${this.escapeHtml(config.binary_path || '')}" placeholder="codex">
                    </div>
                    <div class="form-group">
                        <label class="form-label">CODEX_HOME</label>
                        <input type="text" class="form-input" name="codex_home_path" value="${this.escapeHtml(config.home_path || '')}" placeholder="Default Codex home">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Model</label>
                        ${this._modelPickerHTML('codex_model', config.model, 'Global default', 'codex', { backend: 'codex' })}
                    </div>
                    <div class="form-group">
                        <label class="form-label">Reasoning Effort</label>
                        ${this._effortSelectHTML('codex_reasoning_effort', effort, 'codex', 'codex_model', { backend: 'codex' })}
                    </div>
                    <div class="form-group">
                        <label class="form-label">Service Tier</label>
                        <input type="text" class="form-input" name="codex_service_tier" value="${this.escapeHtml(config.service_tier || '')}" placeholder="Default, flex, or fast">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Approval Policy</label>
                        <select class="form-select" name="codex_approval_policy">
                            ${this._codexOption('on-request', approvalPolicy, 'On Request')}
                            ${this._codexOption('untrusted', approvalPolicy, 'Untrusted')}
                            ${this._codexOption('never', approvalPolicy, 'Never')}
                        </select>
                    </div>
                    <div class="form-group">
                        <label class="form-label">Sandbox Mode</label>
                        <select class="form-select" name="codex_sandbox_mode">
                            ${this._codexOption('workspace-write', sandboxMode, 'Workspace Write')}
                            ${this._codexOption('read-only', sandboxMode, 'Read Only')}
                            ${this._codexOption('danger-full-access', sandboxMode, 'Danger Full Access')}
                        </select>
                    </div>
                </div>
            </div>
        `;
    }

    _renderAntigravityBackendConfig(config = {}, visible = false) {
        const mode = config.mode || '';
        const authMethod = config.auth_method || '';
        const enableMCP = config.enable_mcp !== false;
        return `
            <div id="antigravity-backend-config" class="backend-config-panel ${visible ? '' : 'hidden'}">
                <div class="backend-config-header">
                    <div>
                        <div class="backend-config-title">Antigravity Settings</div>
                        <div class="backend-config-subtitle">OpenPoet drives <code>agy acp</code> over the Agent Client Protocol: the OpenPoet terminal, modals for approvals and agy's questions, and a stored transcript. OpenPoet syncs AGENTS.md, .agents/skills and MCP config. Sign in once on the host with <code>agy</code>.</div>
                    </div>
                </div>
                <div class="backend-config-notice backend-config-notice-warn" id="antigravity-tos-notice" role="note">
                    <strong>Google account rules.</strong> Use only the official, unmodified <code>agy</code> on your own account, for your own work.
                    Never put an Antigravity login in a proxy or another tool (such as CLIProxyAPI): Google suspends the account, and a second violation bans it for good.
                    If a session reports <code>TOS_VIOLATION</code>, stop and appeal at <a href="https://antigravity.google.com/appeal" target="_blank" rel="noopener">antigravity.google.com/appeal</a>.
                    <a href="https://antigravity.google/terms" target="_blank" rel="noopener">Terms</a>
                </div>
                <div class="backend-config-grid">
                    <div class="form-group">
                        <label class="form-label">agy Binary</label>
                        <input type="text" class="form-input" name="antigravity_binary_path" value="${this.escapeHtml(config.binary_path || '')}" placeholder="agy">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Model</label>
                        ${this._modelPickerHTML('antigravity_model', config.model, 'Global default', 'antigravity', { backend: 'antigravity' })}
                    </div>
                    <div class="form-group">
                        <label class="form-label">Reasoning Effort</label>
                        ${this._effortSelectHTML('antigravity_reasoning_effort', config.reasoning_effort || '', 'antigravity', 'antigravity_model', { backend: 'antigravity' })}
                    </div>
                    <div class="form-group">
                        <label class="form-label">Mode</label>
                        <select class="form-select" name="antigravity_mode">
                            ${this._codexOption('', mode, 'agy Default (asks before acting)')}
                            ${this._codexOption('accept-edits', mode, 'Accept Edits')}
                            ${this._codexOption('auto', mode, 'Auto')}
                            ${this._codexOption('plan', mode, 'Plan')}
                        </select>
                    </div>
                    <div class="form-group">
                        <label class="form-label">Agent</label>
                        <input type="text" class="form-input" name="antigravity_agent" value="${this.escapeHtml(config.agent || '')}" placeholder="Default agent">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Sign-in (ACP)</label>
                        <select class="form-select" name="antigravity_auth_method">
                            ${this._codexOption('', authMethod, 'Automatic')}
                            ${this._codexOption('oauth-personal', authMethod, 'Google account')}
                            ${this._codexOption('gemini-api-key', authMethod, 'GEMINI_API_KEY (service env)')}
                            ${this._codexOption('oauth-business', authMethod, 'Gemini Enterprise')}
                            ${this._codexOption('agent-platform', authMethod, 'Agent Platform')}
                        </select>
                    </div>
                    <div class="form-group">
                        <label class="form-checkbox">
                            <input type="checkbox" name="antigravity_enable_mcp" ${enableMCP ? 'checked' : ''}>
                            <span>Give agy the OpenPoet MCP servers</span>
                        </label>
                    </div>
                    <div class="form-group">
                        <label class="form-checkbox">
                            <input type="checkbox" name="antigravity_sandbox" ${config.sandbox ? 'checked' : ''}>
                            <span>Run agy with --sandbox</span>
                        </label>
                    </div>
                    <div class="form-group">
                        <label class="form-checkbox">
                            <input type="checkbox" name="antigravity_auto_approve" ${config.auto_approve ? 'checked' : ''}>
                            <span>Skip agy permission prompts</span>
                        </label>
                    </div>
                </div>
            </div>
        `;
    }

    _renderOpenCodeBackendConfig(config = {}, visible = false) {
        const enableMCP = config.enable_mcp !== false;
        const permissionMode = config.permission_mode || '';
        return `
            <div id="opencode-backend-config" class="backend-config-panel ${visible ? '' : 'hidden'}">
                <div class="backend-config-header">
                    <div>
                        <div class="backend-config-title">OpenCode Settings</div>
                        <div class="backend-config-subtitle">OpenPoet syncs AGENTS.md, .opencode/skills, and opencode.json for this backend.</div>
                    </div>
                </div>
                <div class="backend-config-grid">
                    <div class="form-group">
                        <label class="form-label">OpenCode Binary</label>
                        <input type="text" class="form-input" name="opencode_binary_path" value="${this.escapeHtml(config.binary_path || '')}" placeholder="opencode">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Model</label>
                        ${this._modelPickerHTML('opencode_model', config.model, 'Global default', 'opencode', { backend: 'opencode' })}
                    </div>
                    <div class="form-group">
                        <label class="form-label">Default Agent</label>
                        <input type="text" class="form-input" name="opencode_agent" value="${this.escapeHtml(config.agent || '')}" placeholder="build or plan">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Permission Mode</label>
                        <select class="form-select" name="opencode_permission_mode">
                            ${this._codexOption('', permissionMode, 'OpenCode Default')}
                            ${this._codexOption('ask', permissionMode, 'Ask')}
                            ${this._codexOption('allow', permissionMode, 'Allow')}
                            ${this._codexOption('deny', permissionMode, 'Deny')}
                        </select>
                    </div>
                    <div class="form-group">
                        <label class="form-checkbox">
                            <input type="checkbox" name="opencode_enable_mcp" ${enableMCP ? 'checked' : ''}>
                            <span>Sync MCP servers to opencode.json</span>
                        </label>
                    </div>
                    <div class="form-group">
                        <label class="form-checkbox">
                            <input type="checkbox" name="opencode_auto_approve" ${config.auto_approve ? 'checked' : ''}>
                            <span>Start OpenCode with --auto</span>
                        </label>
                    </div>
                </div>
            </div>
        `;
    }

    // Creates a brand-new project folder under the configured projects root,
    // together with its docker-compose.yml. Distinct from showProjectModal,
    // which registers a directory that already exists.
    async showScaffoldProjectModal() {
        let root = null;
        let reason = '';
        try {
            const info = await this.api('GET', '/projects/scaffold/root');
            if (info.configured) {
                root = info.root;
            } else {
                reason = info.reason || 'The projects root directory is not configured.';
            }
        } catch (error) {
            reason = error.message || 'Could not read the projects root directory.';
        }

        if (!root) {
            this.showModal('New Project Folder', `
                <p style="font-size: 13px; color: var(--color-text-secondary, #999); margin-bottom: 12px;">
                    ${this.escapeHtml(reason)}
                </p>
                <p style="font-size: 13px;">
                    Set a projects root directory under <strong>Settings → Project Creation</strong> before creating project folders.
                </p>
            `, `<button class="btn btn-secondary" onclick="app.hideModal()">Close</button>`);
            return;
        }

        const content = `
            <form id="scaffold-form">
                <div class="form-group">
                    <label class="form-label">Name</label>
                    <input type="text" class="form-input" name="name" oninput="app._updateScaffoldPreview()" required>
                </div>
                <div class="form-group">
                    <label class="form-label">Folder name</label>
                    <input type="text" class="form-input" name="dir_name" placeholder="derived from the name">
                    <small style="display:block;margin-top:6px;font-size:12px;color:var(--color-text-secondary,#999);">
                        Will be created at <code id="scaffold-path-preview">${this.escapeHtml(root)}/…</code>
                    </small>
                </div>
                <div class="form-group">
                    <label class="form-label">docker-compose.yml</label>
                    <textarea class="form-input" name="compose_yaml" rows="12" spellcheck="false"
                        style="font-family: monospace; font-size: 12px;">${this.escapeHtml(this._defaultComposeYAML())}</textarea>
                    <small style="display:block;margin-top:6px;font-size:12px;color:var(--color-text-secondary,#999);">
                        Ports reserved by this installation (8080 and 8081 by default) will be refused. Ask the AI assistant to generate this for a specific stack.
                    </small>
                </div>
                <div class="form-group">
                    <label style="display:flex;align-items:center;gap:8px;cursor:pointer;">
                        <input type="checkbox" name="git_init" checked>
                        <span style="font-size:13px;">Initialize a git repository</span>
                    </label>
                </div>
                <div class="form-group">
                    <label style="display:flex;align-items:center;gap:8px;cursor:pointer;">
                        <input type="checkbox" name="readme" checked>
                        <span style="font-size:13px;">Create a README.md</span>
                    </label>
                </div>
                <div id="scaffold-error" class="form-error" style="display:none;color:var(--color-danger);font-size:12px;margin-top:8px;"></div>
            </form>
        `;

        this._scaffoldRoot = root;
        this.showModal('New Project Folder', content, `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button class="btn btn-primary" onclick="withLoading(this, () => app.scaffoldProject())">Create</button>
        `);
    }

    _defaultComposeYAML() {
        return [
            'services:',
            '  app:',
            '    image: nginx:alpine',
            '    ports:',
            '      - "3000:80"',
            '    restart: unless-stopped',
            ''
        ].join('\n');
    }

    // Mirrors the server-side slug so the preview matches what gets created.
    _slugify(value) {
        return (value || '')
            .toLowerCase()
            .replace(/[^a-z0-9._\- ]+/g, '')
            .replace(/[._\- ]+/g, '-')
            .replace(/^[-._]+|[-._]+$/g, '');
    }

    _updateScaffoldPreview() {
        const form = document.getElementById('scaffold-form');
        const preview = document.getElementById('scaffold-path-preview');
        if (!form || !preview) return;
        const dir = form.dir_name.value.trim() || this._slugify(form.name.value);
        preview.textContent = `${this._scaffoldRoot}/${dir || '…'}`;
    }

    async scaffoldProject() {
        const form = document.getElementById('scaffold-form');
        if (!form) return;
        const errorEl = document.getElementById('scaffold-error');
        const showError = (message) => {
            if (!errorEl) return this._showApiError({ message });
            errorEl.textContent = message;
            errorEl.style.display = '';
        };
        if (errorEl) errorEl.style.display = 'none';

        const name = form.name.value.trim();
        if (!name) return showError('Name is required');
        const compose = form.compose_yaml.value.trim();
        if (!compose) return showError('A docker-compose.yml body is required');

        const payload = {
            name,
            dir_name: form.dir_name.value.trim(),
            compose_yaml: compose,
            git_init: form.git_init.checked,
            files: {},
        };
        if (form.readme.checked) {
            payload.files['README.md'] = `# ${name}\n`;
        }

        try {
            const result = await this.api('POST', '/projects/scaffold', payload);
            this.hideModal();
            this.showToast('Project created', `Created ${result.created_path}`, 'success');
            await this.loadProjects();
        } catch (error) {
            showError(error.message || 'Could not create the project');
        }
    }

    showProjectModal(project = null) {
        const isEdit = project && project.id;
        this._browseEditProjectId = project?.id || null;
        const selectedBackend = project?.backend || 'claude_code';
        const backendConfig = this._parseProjectBackendConfig(project?.backend_config);
        const content = `
            <form id="project-form">
                <div class="form-group">
                    <label class="form-label">Name</label>
                    <input type="text" class="form-input" name="name" value="${this.escapeHtml(project?.name || '')}" required>
                </div>
                <div class="form-group">
                    <label class="form-label">Path</label>
                    <div style="display: flex; gap: 8px;">
                        <input type="text" class="form-input" name="path" value="${this.escapeHtml(project?.path || '')}" required style="flex: 1;">
                        <button type="button" class="btn btn-secondary" onclick="app.browseDirectory()" title="Browse directories">Browse</button>
                    </div>
                </div>
                <div class="form-group">
                    <label class="form-label">Type</label>
                    <select class="form-select" name="type" onchange="app.onProjectTypeChange(this.value)">
                        <option value="local" ${project?.type === 'local' ? 'selected' : ''}>Local</option>
                        <option value="remote" ${project?.type === 'remote' ? 'selected' : ''}>Remote (SSH)</option>
                    </select>
                </div>
                <div class="form-group">
                    <label class="form-label">Backend</label>
                    <select class="form-select" name="backend" onchange="app.onProjectBackendChange()">
                        <option value="claude_code" ${selectedBackend === 'claude_code' ? 'selected' : ''}>Claude Code</option>
                        <option value="copilot" ${selectedBackend === 'copilot' ? 'selected' : ''}>GitHub Copilot CLI</option>
                        <option value="acp" ${selectedBackend === 'acp' ? 'selected' : ''}>Copilot ACP</option>
                        <option value="codex" ${selectedBackend === 'codex' ? 'selected' : ''}>OpenAI Codex</option>
                        <option value="opencode" ${selectedBackend === 'opencode' ? 'selected' : ''}>OpenCode</option>
                        <option value="antigravity" ${selectedBackend === 'antigravity' ? 'selected' : ''}>Google Antigravity</option>
                    </select>
                </div>
				${this._renderClaudeBackendConfig(backendConfig, selectedBackend === 'claude_code')}
                ${this._renderCodexBackendConfig(backendConfig, selectedBackend === 'codex')}
                ${this._renderOpenCodeBackendConfig(backendConfig, selectedBackend === 'opencode')}
                ${this._renderAntigravityBackendConfig(backendConfig, selectedBackend === 'antigravity')}
                <div class="form-group">
                    <label class="form-label">Tags</label>
                    <div id="project-tag-select" class="tag-select-container">
                        ${(this._allTags || []).length === 0
                            ? '<span style="color:var(--color-text-muted);font-size:12px;">No tags yet. Create tags using the Manage Tags button on the Projects page.</span>'
                            : (this._allTags || []).map(t => `
                                <label class="tag-select-option" style="--tag-color:${SafeHTML.color(t.color)}">
                                    <input type="checkbox" name="project_tags" value="${t.id}"
                                           ${(project?.tags || []).some(pt => pt.id === t.id) ? 'checked' : ''}>
                                    <span class="tag-chip" style="background:${SafeHTML.color(t.color)}22;color:${SafeHTML.color(t.color)}">${this.escapeHtml(t.name)}</span>
                                </label>
                            `).join('')
                        }
                    </div>
                </div>
                <div class="form-group">
                    <label class="form-label" style="display: flex; align-items: center; gap: 8px;">
                        Tool Policy
                        <span style="font-size: 11px; font-weight: normal; color: var(--color-text-muted);">(click to expand)</span>
                    </label>
                    <div class="tp-context-section" style="margin-bottom: 4px;">
                        <div class="tp-context-header" onclick="app.toggleProjectToolPolicy()">
                            <span class="tp-context-arrow" id="tp-project-arrow">&#9654;</span>
                            <span>Override global policy for this project</span>
                            <span class="tp-context-summary" id="tp-project-summary" style="font-size: 11px;">Inheriting global</span>
                        </div>
                        <div id="tp-project-body" style="display:none;">
                            <div style="padding: 8px 12px; border-top: 1px solid var(--color-border);">
                                <div class="form-checkbox" style="margin-bottom: 8px;">
                                    <input type="checkbox" id="tp-project-override" onchange="app.onProjectPolicyOverrideChange()">
                                    <label>Enable per-project override</label>
                                </div>
                                <div id="tp-project-tools" style="display:none;">
                                    <div style="display: flex; gap: 8px; margin-bottom: 6px;">
                                        <button class="btn btn-sm btn-secondary" onclick="app.tpProjectSelectAll(true)">Select All</button>
                                        <button class="btn btn-sm btn-secondary" onclick="app.tpProjectSelectAll(false)">Deselect All</button>
                                    </div>
                                    <div class="tp-tool-grid" id="tp-project-tool-grid"></div>
                                </div>
                            </div>
                        </div>
                    </div>
                    <input type="hidden" name="tool_policy" id="project-tool-policy-value" value="${this.escapeHtml(project?.tool_policy || '')}">
                </div>
                <div class="form-group">
                    <label class="form-label">Task Verification Auto-Approval</label>
                    <p style="margin-bottom: 8px; color: var(--text-secondary, #999); font-size: 12px;">
                        Override the global default for future transitions to Awaiting Approval. Existing pending tasks are not changed.
                    </p>
                    <select class="form-select" name="task_auto_approve_verification">
                        <option value="inherit" ${(project?.task_auto_approve_verification || 'inherit') === 'inherit' ? 'selected' : ''}>Inherit global setting</option>
                        <option value="enabled" ${project?.task_auto_approve_verification === 'enabled' ? 'selected' : ''}>Enabled for this project</option>
                        <option value="disabled" ${project?.task_auto_approve_verification === 'disabled' ? 'selected' : ''}>Disabled for this project</option>
                    </select>
                </div>
                <div class="form-group">
                    <label class="form-label" style="color: var(--color-warning, #d29922);">&#9888; Dangerously Skip Permissions</label>
                    <p style="margin-bottom: 8px; color: var(--text-secondary, #999); font-size: 12px;">
                        When enabled, you will be prompted each time a session starts to optionally
                        skip all permission checks. The AI will be able to execute any action without confirmation.
                    </p>
                    <label style="display: flex; align-items: center; gap: 8px; cursor: pointer;">
                        <input type="checkbox" name="dangerously_skip_permissions"
                               ${project?.dangerously_skip_permissions ? 'checked' : ''}>
                        <span style="font-size: 13px;">Allow skip-permissions option for this project</span>
                    </label>
                </div>
                <div id="ssh-fields" class="${project?.type !== 'remote' ? 'hidden' : ''}">
                    <div class="form-group">
                        <label class="form-label">SSH Host</label>
                        <input type="text" class="form-input" name="ssh_host" value="${this.escapeHtml(project?.ssh_host?.String || '')}">
                    </div>
                    <div class="form-group">
                        <label class="form-label">SSH Port</label>
                        <input type="number" class="form-input" name="ssh_port" value="${project?.ssh_port?.Int64 || 22}">
                    </div>
                    <div class="form-group">
                        <label class="form-label">SSH User</label>
                        <input type="text" class="form-input" name="ssh_user" value="${this.escapeHtml(project?.ssh_user?.String || '')}">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Auth Type</label>
                        <select class="form-select" name="ssh_auth_type" onchange="app.toggleSSHCredentialField(this.value)">
                            <option value="default_keys" ${!project?.ssh_auth_type?.String || project?.ssh_auth_type?.String === 'default_keys' ? 'selected' : ''}>Default SSH Keys (~/.ssh/)</option>
                            <option value="password" ${project?.ssh_auth_type?.String === 'password' ? 'selected' : ''}>Password</option>
                            <option value="key" ${project?.ssh_auth_type?.String === 'key' ? 'selected' : ''}>Private Key</option>
                        </select>
                    </div>
                    <div class="form-group ${!project?.ssh_auth_type?.String || project?.ssh_auth_type?.String === 'default_keys' ? 'hidden' : ''}" id="ssh-credential-group">
                        <label class="form-label">
                            Credential (Password or Key)
                            ${isEdit && project?.has_credential ? '<span style="color: var(--color-success, #3fb950); font-size: 12px; margin-left: 8px;">&#10003; Credential stored</span>' : ''}
                        </label>
                        <textarea class="form-textarea" name="ssh_credential" placeholder="${isEdit && project?.has_credential ? 'Leave empty to keep existing credential, or paste new one to replace' : 'Enter password or paste private key'}"></textarea>
                    </div>
                </div>
            </form>
        `;

        const actions = `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            ${isEdit ? `<button class="btn btn-danger" onclick="app.deleteProject(${project.id})">Delete</button>` : ''}
            <button class="btn btn-primary" onclick="withLoading(this, () => app.saveProject(${project?.id || 'null'}))">${isEdit ? 'Save' : 'Create'}</button>
        `;

        this.showModal(isEdit ? 'Edit Project' : 'New Project', content, actions);
        this._populateProjectToolPolicy(project?.tool_policy || '');
        this.onProjectTypeChange(project?.type || 'local');
        this.onProjectBackendChange();
        this.initModelPickers(document.getElementById('project-form'));
        this.initEffortSelects(document.getElementById('project-form'));
    }

    async _populateProjectToolPolicy(policyJson) {
        // Load tools if not cached
        if (!this._tpTools) {
            try { this._tpTools = await this.api('GET', '/config/mcp-tools'); } catch(e) { return; }
        }
        const grid = document.getElementById('tp-project-tool-grid');
        if (!grid) return;

        let policy = null;
        try { if (policyJson) policy = JSON.parse(policyJson); } catch(e) {}
        const hasOverride = policy && policy.mode;
        const denied = new Set(policy?.denied || []);
        const allowed = new Set(policy?.allowed || []);
        const mode = policy?.mode || 'allow_all';

        grid.innerHTML = this._tpTools.map(t => {
            let checked;
            if (mode === 'deny_all') {
                checked = allowed.has(t.name);
            } else {
                checked = !denied.has(t.name);
            }
            const shortDesc = t.description.length > 60 ? t.description.slice(0, 60) + '...' : t.description;
            return `<label class="tp-tool-item" title="${this.escapeHtml(t.description)}">
                <input type="checkbox" data-ctx="project" data-tool="${this.escapeHtml(t.name)}" ${checked ? 'checked' : ''}>
                <span class="tp-tool-name">${this.escapeHtml(t.name)}</span>
                <span class="tp-tool-desc">${this.escapeHtml(shortDesc)}</span>
            </label>`;
        }).join('');

        const overrideCb = document.getElementById('tp-project-override');
        const toolsDiv = document.getElementById('tp-project-tools');
        const summaryEl = document.getElementById('tp-project-summary');
        if (overrideCb) overrideCb.checked = hasOverride;
        if (toolsDiv) toolsDiv.style.display = hasOverride ? '' : 'none';
        if (summaryEl) summaryEl.textContent = hasOverride ? `Custom (${mode})` : 'Inheriting global';

        // Listen for changes to update hidden field
        grid.addEventListener('change', () => this._syncProjectPolicyHidden());
    }

    toggleProjectToolPolicy() {
        const body = document.getElementById('tp-project-body');
        const arrow = document.getElementById('tp-project-arrow');
        if (!body) return;
        const open = body.style.display !== 'none';
        body.style.display = open ? 'none' : '';
        if (arrow) arrow.innerHTML = open ? '&#9654;' : '&#9660;';
    }

    onProjectPolicyOverrideChange() {
        const enabled = document.getElementById('tp-project-override')?.checked;
        const toolsDiv = document.getElementById('tp-project-tools');
        const summaryEl = document.getElementById('tp-project-summary');
        if (toolsDiv) toolsDiv.style.display = enabled ? '' : 'none';
        if (summaryEl) summaryEl.textContent = enabled ? 'Custom' : 'Inheriting global';
        this._syncProjectPolicyHidden();
    }

    tpProjectSelectAll(checked) {
        document.querySelectorAll('input[data-ctx="project"]').forEach(cb => cb.checked = checked);
        this._syncProjectPolicyHidden();
    }

    _syncProjectPolicyHidden() {
        const hidden = document.getElementById('project-tool-policy-value');
        if (!hidden) return;

        const override = document.getElementById('tp-project-override')?.checked;
        if (!override) {
            hidden.value = '';
            return;
        }

        const all = document.querySelectorAll('input[data-ctx="project"]');
        const checked = document.querySelectorAll('input[data-ctx="project"]:checked');

        if (checked.length === all.length) {
            hidden.value = JSON.stringify({ mode: 'allow_all' });
        } else if (checked.length === 0) {
            hidden.value = JSON.stringify({ mode: 'deny_all' });
        } else if (checked.length <= all.length / 2) {
            const allowed = Array.from(checked).map(cb => cb.dataset.tool);
            hidden.value = JSON.stringify({ mode: 'deny_all', allowed });
        } else {
            const unchecked = document.querySelectorAll('input[data-ctx="project"]:not(:checked)');
            const denied = Array.from(unchecked).map(cb => cb.dataset.tool);
            hidden.value = JSON.stringify({ mode: 'allow_all', denied });
        }
    }

    onProjectTypeChange(type) {
        this.toggleSSHFields(type);
        this.updateProjectBackendAvailability();
		this.onClaudeProviderChange();
    }

    toggleSSHFields(type) {
        document.getElementById('ssh-fields')?.classList.toggle('hidden', type !== 'remote');
    }

    onProjectBackendChange() {
        const backend = document.querySelector('#project-form [name="backend"]')?.value || 'claude_code';
		const claudeConfig = document.getElementById('claude-backend-config');
		if (claudeConfig) {
			claudeConfig.classList.toggle('hidden', backend !== 'claude_code');
		}
        const codexConfig = document.getElementById('codex-backend-config');
        if (codexConfig) {
            codexConfig.classList.toggle('hidden', backend !== 'codex');
        }
        const openCodeConfig = document.getElementById('opencode-backend-config');
        if (openCodeConfig) {
            openCodeConfig.classList.toggle('hidden', backend !== 'opencode');
        }
        document.getElementById('antigravity-backend-config')?.classList.toggle('hidden', backend !== 'antigravity');
		this.onClaudeProviderChange();
        this.updateProjectBackendAvailability();
    }

	onClaudeProviderChange() {
		const form = document.getElementById('project-form');
		if (!form) return;
		const isClaude = form.querySelector('[name="backend"]')?.value === 'claude_code';
		const providerSelect = form.querySelector('[name="claude_provider"]');
		const isOpenAI = isClaude && providerSelect?.value === 'openai_oauth';
		for (const id of ['claude-openai-profile-group', 'claude-openai-model-group', 'claude-openai-effort-group', 'claude-openai-small-model-group', 'claude-openai-local-note']) {
			document.getElementById(id)?.classList.toggle('hidden', !isOpenAI);
		}
		for (const id of ['claude-anthropic-model-group', 'claude-anthropic-effort-group']) {
			document.getElementById(id)?.classList.toggle('hidden', !isClaude || isOpenAI);
		}
	}

    updateProjectBackendAvailability() {
        const form = document.getElementById('project-form');
        if (!form) return;

        form.querySelector('[name="backend"]')?.querySelector('option[value="codex"]')?.removeAttribute('disabled');
        form.querySelector('[name="backend"]')?.querySelector('option[value="opencode"]')?.removeAttribute('disabled');
    }

    toggleSSHCredentialField(authType) {
        const el = document.getElementById('ssh-credential-group');
        if (el) el.classList.toggle('hidden', authType === 'default_keys');
    }

    _trimFormValue(formData, key) {
        return (formData.get(key) || '').trim();
    }

    _buildProjectBackendConfig(formData) {
        const backend = formData.get('backend') || 'claude_code';
		if (backend === 'claude_code') {
			const provider = this._trimFormValue(formData, 'claude_provider') || 'anthropic';
			if (provider === 'openai_oauth') {
				const config = {
					provider: 'openai_oauth',
					provider_config_id: parseInt(formData.get('claude_openai_profile_id'), 10) || 0,
					model: this._trimFormValue(formData, 'claude_openai_model')
				};
				const smallModel = this._trimFormValue(formData, 'claude_openai_small_model');
				if (smallModel) config.small_model = smallModel;
				const openaiEffort = this._trimFormValue(formData, 'claude_openai_effort');
				if (openaiEffort) config.reasoning_effort = openaiEffort;
				return JSON.stringify(config);
			}
			const config = { provider: 'anthropic' };
			const model = this._trimFormValue(formData, 'claude_anthropic_model');
			if (model) config.model = model;
			const effort = this._trimFormValue(formData, 'claude_anthropic_effort');
			if (effort) config.reasoning_effort = effort;
			return JSON.stringify(config);
		}
        if (backend === 'codex') {
            const config = {
                runtime: this._trimFormValue(formData, 'codex_runtime') || 'app-server',
                approval_policy: this._trimFormValue(formData, 'codex_approval_policy') || 'on-request',
                sandbox_mode: this._trimFormValue(formData, 'codex_sandbox_mode') || 'workspace-write'
            };
            const optionalFields = [
                ['binary_path', 'codex_binary_path'],
                ['home_path', 'codex_home_path'],
                ['model', 'codex_model'],
                ['reasoning_effort', 'codex_reasoning_effort'],
                ['service_tier', 'codex_service_tier']
            ];
            for (const [configKey, formKey] of optionalFields) {
                const value = this._trimFormValue(formData, formKey);
                if (value) config[configKey] = value;
            }
            return JSON.stringify(config);
        }

        if (backend === 'opencode') {
            const config = {
                enable_mcp: formData.get('opencode_enable_mcp') === 'on',
                auto_approve: formData.get('opencode_auto_approve') === 'on'
            };
            const optionalFields = [
                ['binary_path', 'opencode_binary_path'],
                ['model', 'opencode_model'],
                ['agent', 'opencode_agent'],
                ['permission_mode', 'opencode_permission_mode']
            ];
            for (const [configKey, formKey] of optionalFields) {
                const value = this._trimFormValue(formData, formKey);
                if (value) config[configKey] = value;
            }
            return JSON.stringify(config);
        }

        if (backend === 'antigravity') {
            const config = {
                // ACP is the only Antigravity runtime (the agy TUI is not supported).
                runtime: 'acp',
                enable_mcp: formData.get('antigravity_enable_mcp') === 'on',
                sandbox: formData.get('antigravity_sandbox') === 'on',
                auto_approve: formData.get('antigravity_auto_approve') === 'on'
            };
            const optionalFields = [
                ['binary_path', 'antigravity_binary_path'],
                ['model', 'antigravity_model'],
                ['reasoning_effort', 'antigravity_reasoning_effort'],
                ['mode', 'antigravity_mode'],
                ['agent', 'antigravity_agent'],
                ['auth_method', 'antigravity_auth_method']
            ];
            for (const [configKey, formKey] of optionalFields) {
                const value = this._trimFormValue(formData, formKey);
                if (value) config[configKey] = value;
            }
            return JSON.stringify(config);
        }

        // Explicitly clear settings owned by a previous backend. Omitting this
        // field on update would preserve (for example) a Codex model on a project
        // that was switched to Claude Code.
        return '{}';
    }

    async saveProject(projectId) {
        this._clearFieldErrors();
        const form = document.getElementById('project-form');
        const formData = new FormData(form);
        const credentialFromFormData = formData.get('ssh_credential');
        const credentialFromDOM = document.querySelector('#project-form textarea[name="ssh_credential"]')?.value;
        const ssh_credential = credentialFromFormData || credentialFromDOM || '';
        console.log('[saveProject] credential from FormData:', credentialFromFormData?.length || 0, 'from DOM:', credentialFromDOM?.length || 0);

        const name = (formData.get('name') || '').trim();
        const path = (formData.get('path') || '').trim();

        if (!name) {
            this._showFieldError('name', 'Name is required');
            return;
        }
        if (!path) {
            this._showFieldError('path', 'Path is required');
            return;
        }

        const projectType = formData.get('type') || 'local';
        const backend = formData.get('backend') || 'claude_code';
		if (backend === 'claude_code' && formData.get('claude_provider') === 'openai_oauth') {
			if (!parseInt(formData.get('claude_openai_profile_id'), 10)) {
				this._showFieldError('claude_openai_profile_id', 'Select an OpenAI OAuth profile');
				return;
			}
			if (!this._trimFormValue(formData, 'claude_openai_model')) {
				this._showFieldError('claude_openai_model', 'OpenAI model is required');
				return;
			}
		}

        const data = {
            name,
            path,
            type: projectType,
            backend,
            ssh_host: formData.get('ssh_host'),
            ssh_port: parseInt(formData.get('ssh_port')) || 22,
            ssh_user: formData.get('ssh_user'),
            ssh_auth_type: formData.get('ssh_auth_type'),
            ssh_credential,
            tool_policy: formData.get('tool_policy') || '',
            task_auto_approve_verification: formData.get('task_auto_approve_verification') || 'inherit',
            dangerously_skip_permissions: form.querySelector('[name="dangerously_skip_permissions"]')?.checked || false
        };
        const backendConfig = this._buildProjectBackendConfig(formData);
        data.backend_config = backendConfig;

        try {
            let savedProject;
            if (projectId) {
                savedProject = await this.api('PUT', `/projects/${projectId}`, data);
            } else {
                savedProject = await this.api('POST', '/projects', data);
            }
            const pid = projectId || savedProject?.id;
            if (pid) {
                const tagCheckboxes = document.querySelectorAll('#project-tag-select input[name="project_tags"]:checked');
                const tagIds = Array.from(tagCheckboxes).map(cb => parseInt(cb.value));
                await this.api('PUT', `/projects/${pid}/tags`, { tag_ids: tagIds });
            }
            this.hideModal();
            this.showToast('Success', 'Project saved', 'success');
            this.loadProjects();
        } catch (error) {
            const msg = error?.message || error?.error || String(error);
            if (msg.toLowerCase().includes('path') || msg.toLowerCase().includes('directory')) {
                this._showFieldError('path', msg);
            } else {
                this._showApiError(error);
            }
        }
    }

    _showFieldError(fieldName, message) {
        const existing = document.querySelector(`#project-form .field-error[data-field="${fieldName}"]`);
        if (existing) existing.remove();

        const field = document.querySelector(`#project-form [name="${fieldName}"]`);
        if (!field) return;

        field.style.borderColor = 'var(--color-danger)';

        const errorEl = document.createElement('div');
        errorEl.className = 'field-error';
        errorEl.dataset.field = fieldName;
        errorEl.textContent = message;
        errorEl.style.cssText = 'color: var(--color-danger); font-size: 12px; margin-top: 4px;';

        // Insert after the field's parent container (handles the flex wrapper for path)
        const container = field.closest('.form-group');
        if (container) {
            container.appendChild(errorEl);
        } else {
            field.parentNode.insertBefore(errorEl, field.nextSibling);
        }

        field.focus();

        const clearError = () => {
            field.style.borderColor = '';
            errorEl.remove();
            field.removeEventListener('input', clearError);
            field.removeEventListener('change', clearError);
        };
        field.addEventListener('input', clearError);
        field.addEventListener('change', clearError);
    }

    _getTagColors() {
        return [
            '#7aa2f7', '#9ece6a', '#f7768e', '#e0af68', '#bb9af7',
            '#7dcfff', '#ff9e64', '#73daca', '#c0caf5', '#565f89',
        ];
    }

    showManageTagsModal() {
        const tags = this._allTags || [];
        const colors = this._getTagColors();

        const renderTagList = () => {
            const list = document.getElementById('manage-tags-list');
            if (!list) return;
            if (tags.length === 0) {
                list.innerHTML = '<div style="color:var(--color-text-muted);padding:12px 0;">No tags yet. Create one below.</div>';
                return;
            }
            list.innerHTML = tags.map(t => `
                <div class="manage-tag-row" data-tag-id="${t.id}">
                    <span class="tag-chip" style="background:${SafeHTML.color(t.color)}22;color:${SafeHTML.color(t.color)}">${this.escapeHtml(t.name)}</span>
                    ${t.coordination === 1 ? '<span class="tag-coord-badge" title="Coordination group: coordinator sessions act on the projects with this tag" style="font-size:11px;padding:1px 6px;border-radius:8px;border:1px solid var(--color-border);color:var(--color-text-muted);margin-left:6px;white-space:nowrap;">group</span>' : ''}
                    <div style="display:flex;gap:4px;margin-left:auto;">
                        <button class="btn btn-secondary btn-sm" onclick="app._editTag(${t.id})" title="Edit">
                            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M11 4H4a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-7"/><path d="M18.5 2.5a2.121 2.121 0 0 1 3 3L12 15l-4 1 1-4 9.5-9.5z"/></svg>
                        </button>
                        <button class="btn btn-danger btn-sm" onclick="app._deleteTag(${t.id})" title="Delete">
                            <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="3 6 5 6 21 6"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/></svg>
                        </button>
                    </div>
                </div>
            `).join('');
        };

        const content = `
            <div id="manage-tags-list" style="margin-bottom:16px;"></div>
            <div style="border-top:1px solid var(--color-border);padding-top:12px;">
                <div style="font-weight:600;margin-bottom:8px;font-size:13px;">New Tag</div>
                <div style="display:flex;gap:8px;align-items:center;margin-bottom:8px;">
                    <input type="text" id="new-tag-name" class="form-input" placeholder="Tag name" style="flex:1;">
                    <button class="btn btn-primary btn-sm" onclick="app._createTag()">Add</button>
                </div>
                <div class="tag-color-picker" id="new-tag-colors">
                    ${colors.map((c, i) =>
                        `<span class="tag-color-dot ${i === 0 ? 'active' : ''}" style="background:${c}" data-color="${c}" onclick="app._selectNewTagColor(this)"></span>`
                    ).join('')}
                </div>
                <label style="display:flex;align-items:center;gap:8px;margin-top:10px;font-size:13px;cursor:pointer;">
                    <input type="checkbox" id="new-tag-coordination">
                    <span>Coordination group</span>
                </label>
                <div style="font-size:12px;color:var(--color-text-muted);margin-top:4px;">Coordination groups define the scope of coordinator sessions: projects with this tag become members of the group.</div>
            </div>
        `;

        const actions = `<button class="btn btn-secondary" onclick="app.hideModal()">Close</button>`;
        this.showModal('Manage Tags', content, actions);
        this._newTagColor = colors[0];
        renderTagList();
    }

    _selectNewTagColor(el) {
        document.querySelectorAll('#new-tag-colors .tag-color-dot').forEach(d => d.classList.remove('active'));
        el.classList.add('active');
        this._newTagColor = el.dataset.color;
    }

    async _createTag() {
        const input = document.getElementById('new-tag-name');
        const name = input?.value?.trim();
        if (!name) return;

        const coordination = !!document.getElementById('new-tag-coordination')?.checked;

        try {
            const tag = await this.api('POST', '/tags', { name, color: this._newTagColor, coordination });
            this._allTags.push(tag);
            input.value = '';
            this.showManageTagsModal();
            this.renderTagFilterBar();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async _editTag(tagId) {
        const tag = this._allTags.find(t => t.id === tagId);
        if (!tag) return;

        const colors = this._getTagColors();
        const content = `
            <div class="form-group">
                <label class="form-label">Name</label>
                <input type="text" id="edit-tag-name" class="form-input" value="${this.escapeHtml(tag.name)}">
            </div>
            <div class="form-group">
                <label class="form-label">Color</label>
                <div class="tag-color-picker" id="edit-tag-colors">
                    ${colors.map(c =>
                        `<span class="tag-color-dot ${c === tag.color ? 'active' : ''}" style="background:${c}" data-color="${c}" onclick="app._selectEditTagColor(this)"></span>`
                    ).join('')}
                </div>
            </div>
            <div class="form-group">
                <label style="display:flex;align-items:center;gap:8px;font-size:13px;cursor:pointer;">
                    <input type="checkbox" id="edit-tag-coordination" ${tag.coordination === 1 ? 'checked' : ''}>
                    <span>Coordination group</span>
                </label>
                <div style="font-size:12px;color:var(--color-text-muted);margin-top:4px;">Coordination groups define the scope of coordinator sessions: projects with this tag become members of the group.</div>
            </div>
            <div style="margin-top:12px;">
                <span>Preview: </span><span class="tag-chip" id="edit-tag-preview" style="background:${SafeHTML.color(tag.color)}22;color:${SafeHTML.color(tag.color)}">${this.escapeHtml(tag.name)}</span>
            </div>
        `;

        const actions = `
            <button class="btn btn-secondary" onclick="app.showManageTagsModal()">Back</button>
            <button class="btn btn-primary" onclick="app._saveEditTag(${tagId})">Save</button>
        `;
        this.showModal('Edit Tag', content, actions);
        this._editTagColor = tag.color;

        // Live preview
        const nameInput = document.getElementById('edit-tag-name');
        if (nameInput) {
            nameInput.addEventListener('input', () => {
                const preview = document.getElementById('edit-tag-preview');
                if (preview) preview.textContent = nameInput.value || tag.name;
            });
        }
    }

    _selectEditTagColor(el) {
        document.querySelectorAll('#edit-tag-colors .tag-color-dot').forEach(d => d.classList.remove('active'));
        el.classList.add('active');
        this._editTagColor = el.dataset.color;
        const preview = document.getElementById('edit-tag-preview');
        if (preview) {
            preview.style.background = el.dataset.color + '22';
            preview.style.color = el.dataset.color;
        }
    }

    async _saveEditTag(tagId) {
        const name = document.getElementById('edit-tag-name')?.value?.trim();
        if (!name) return;

        const coordination = !!document.getElementById('edit-tag-coordination')?.checked;

        try {
            const updated = await this.api('PUT', `/tags/${tagId}`, { name, color: this._editTagColor, coordination });
            const idx = this._allTags.findIndex(t => t.id === tagId);
            if (idx >= 0) this._allTags[idx] = updated;
            this.showManageTagsModal();
            this.renderTagFilterBar();
            this.renderProjects();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async _deleteTag(tagId) {
        const tag = this._allTags.find(t => t.id === tagId);
        if (!confirm(`Delete tag "${tag?.name}"? It will be removed from all projects.`)) return;

        try {
            await this.api('DELETE', `/tags/${tagId}`);
            this._allTags = this._allTags.filter(t => t.id !== tagId);
            this.showManageTagsModal();
            this.renderTagFilterBar();
            this.loadProjects();
        } catch (error) {
            this._showApiError(error);
        }
    }

    _clearFieldErrors() {
        document.querySelectorAll('#project-form .field-error').forEach(el => el.remove());
        document.querySelectorAll('#project-form .form-input, #project-form .form-select, #project-form .form-textarea')
            .forEach(el => el.style.borderColor = '');
    }

    async browseDirectory() {
        const form = document.getElementById('project-form');
        if (!form) return;

        const projectType = form.querySelector('[name="type"]')?.value || 'local';
        const currentPath = form.querySelector('[name="path"]')?.value?.trim() || '';

        // Save all form state so we can restore it after the picker closes
        this._savedProjectForm = {
            id: this._browseEditProjectId || null,
            name: form.querySelector('[name="name"]')?.value || '',
            path: currentPath,
            type: projectType,
            backend: form.querySelector('[name="backend"]')?.value || 'claude_code',
            backend_config: this._buildProjectBackendConfig(new FormData(form)) || '',
            tool_policy: form.querySelector('[name="tool_policy"]')?.value || '',
            ssh_host: form.querySelector('[name="ssh_host"]')?.value || '',
            ssh_port: form.querySelector('[name="ssh_port"]')?.value || '22',
            ssh_user: form.querySelector('[name="ssh_user"]')?.value || '',
            ssh_auth_type: form.querySelector('[name="ssh_auth_type"]')?.value || 'password',
            ssh_credential: form.querySelector('[name="ssh_credential"]')?.value || ''
        };

        this._browseProjectType = projectType;
        this._browseSSHData = null;

        if (projectType === 'remote') {
            this._browseSSHData = {
                ssh_host: this._savedProjectForm.ssh_host,
                ssh_port: parseInt(this._savedProjectForm.ssh_port) || 22,
                ssh_user: this._savedProjectForm.ssh_user,
                ssh_auth_type: this._savedProjectForm.ssh_auth_type,
                ssh_credential: this._savedProjectForm.ssh_credential,
                // The edit form never re-displays a saved password or private
                // key, so the backend falls back to the stored one for this
                // project when the field is left untouched.
                project_id: this._savedProjectForm.id || 0
            };
            if (!this._browseSSHData.ssh_host || !this._browseSSHData.ssh_user) {
                this._showFieldError('ssh_host', 'Fill in SSH host and user before browsing');
                return;
            }
        }

        this._showDirectoryPicker(currentPath || null);
    }

    async _showDirectoryPicker(startPath) {
        const content = `
            <div id="dir-picker">
                <div style="display: flex; gap: 8px; margin-bottom: 12px; align-items: center;">
                    <input type="text" class="form-input" id="dir-picker-path" placeholder="/" style="flex: 1; font-family: monospace; font-size: 13px;">
                    <button class="btn btn-secondary btn-sm" onclick="app._browseToPath()" title="Go to path">Go</button>
                </div>
                <div id="dir-picker-list" style="max-height: 350px; overflow-y: auto; border: 1px solid var(--color-border); border-radius: 6px;">
                    <div style="padding: 16px; color: var(--color-text-muted);">Loading...</div>
                </div>
                <div id="dir-picker-error" style="color: var(--color-danger); font-size: 12px; margin-top: 8px; display: none;"></div>
            </div>
        `;

        const actions = `
            <button class="btn btn-secondary" onclick="app._closeDirPicker()">Cancel</button>
            <button class="btn btn-primary" onclick="app._selectDirectory()">Select this directory</button>
        `;

        this.showModal('Browse Directory', content, actions);
        this._loadDirectoryListing(startPath);
    }

    async _loadDirectoryListing(path) {
        const listEl = document.getElementById('dir-picker-list');
        const pathEl = document.getElementById('dir-picker-path');
        const errorEl = document.getElementById('dir-picker-error');
        if (!listEl) return;

        listEl.innerHTML = '<div style="padding: 16px; color: var(--color-text-muted);">Loading...</div>';
        if (errorEl) errorEl.style.display = 'none';

        try {
            let data;
            if (this._browseProjectType === 'remote') {
                // Empty path lets the backend start at the remote home directory,
                // which is what a Windows host needs ("/" only lists drive roots).
                const body = { ...this._browseSSHData, path: path || '' };
                const resp = await fetch('/api/browse/remote', {
                    method: 'POST',
                    headers: { 'Content-Type': 'application/json' },
                    body: JSON.stringify(body)
                });
                if (!resp.ok) {
                    const err = await resp.json().catch(() => ({}));
                    throw new Error(err.error || 'Failed to browse remote directory');
                }
                data = await resp.json();
            } else {
                const queryPath = path ? `?path=${encodeURIComponent(path)}` : '';
                const resp = await fetch(`/api/browse${queryPath}`);
                if (!resp.ok) {
                    const err = await resp.json().catch(() => ({}));
                    throw new Error(err.error || 'Failed to browse directory');
                }
                data = await resp.json();
            }

            this._browseCurrentPath = data.current;
            if (pathEl) pathEl.value = data.current;

            let html = '';

            // Parent directory — remote Windows hosts report native paths
            // ("C:\Users\dev"), so pick the separator the path actually uses.
            const sep = data.current.includes('\\') ? '\\' : '/';
            const isWindowsPath = /^[A-Za-z]:\\/.test(data.current);
            const isRoot = isWindowsPath ? /^[A-Za-z]:\\?$/.test(data.current) : data.current === '/';
            let parent = data.current.split(sep).slice(0, -1).join(sep);
            if (!parent) parent = isWindowsPath ? '/' : '/';
            else if (isWindowsPath && /^[A-Za-z]:$/.test(parent)) parent = parent + '\\';
            if (!isRoot) {
                html += `
                    <div class="file-item directory" onclick="app._loadDirectoryListing('${this._escapeAttr(parent)}')" style="padding: 8px 12px; cursor: pointer; display: flex; align-items: center; gap: 8px; border-bottom: 1px solid var(--color-border);">
                        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                            <polyline points="15 18 9 12 15 6"></polyline>
                        </svg>
                        <span style="color: var(--color-text-muted);">..</span>
                    </div>
                `;
            }

            const entries = data.entries || [];
            if (entries.length === 0 && data.current === '/') {
                html += '<div style="padding: 16px; color: var(--color-text-muted);">No subdirectories</div>';
            }

            for (const entry of entries) {
                html += `
                    <div class="file-item directory" onclick="app._loadDirectoryListing('${this._escapeAttr(entry.path)}')" style="padding: 8px 12px; cursor: pointer; display: flex; align-items: center; gap: 8px; border-bottom: 1px solid var(--color-border);">
                        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="var(--color-primary)" stroke-width="2">
                            <path d="M22 19a2 2 0 0 1-2 2H4a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h5l2 3h9a2 2 0 0 1 2 2z"></path>
                        </svg>
                        <span>${this.escapeHtml(entry.name)}</span>
                    </div>
                `;
            }

            if (entries.length === 0 && data.current !== '/') {
                html += '<div style="padding: 16px; color: var(--color-text-muted);">No subdirectories</div>';
            }

            listEl.innerHTML = html;
        } catch (error) {
            listEl.innerHTML = '';
            if (errorEl) {
                errorEl.textContent = error.message;
                errorEl.style.display = '';
            }
        }
    }

    _browseToPath() {
        const pathEl = document.getElementById('dir-picker-path');
        if (pathEl && pathEl.value.trim()) {
            this._loadDirectoryListing(pathEl.value.trim());
        }
    }

    _selectDirectory() {
        const path = this._browseCurrentPath;
        if (!path) return;

        // Standalone pickers (settings, scaffold) hand the path to a callback
        // instead of going through the project-form snapshot.
        if (this._dirPickerOnSelect) {
            const cb = this._dirPickerOnSelect;
            this._dirPickerOnSelect = null;
            this.hideModal();
            cb(path);
            return;
        }

        // Update the saved form state with the selected path
        if (this._savedProjectForm) {
            this._savedProjectForm.path = path;
        }
        this._restoreProjectForm();
    }

    _closeDirPicker() {
        if (this._dirPickerOnSelect) {
            this._dirPickerOnSelect = null;
            this.hideModal();
            return;
        }
        this._restoreProjectForm();
    }

    // Opens the directory picker standalone and calls back with the chosen path.
    pickDirectory(startPath, onSelect) {
        this._browseProjectType = 'local';
        this._dirPickerOnSelect = onSelect;
        this._showDirectoryPicker(startPath || null);
    }

    browseProjectsRoot() {
        const input = document.getElementById('projects-root-path');
        const start = input && input.value.trim() ? input.value.trim() : null;
        this.pickDirectory(start, (path) => {
            // The settings view is still mounted behind the modal.
            const el = document.getElementById('projects-root-path');
            if (el) el.value = path;
        });
    }

    async saveProjectsRootPath() {
        const input = document.getElementById('projects-root-path');
        if (!input) return;
        const value = input.value.trim();
        const hint = document.getElementById('projects-root-hint');
        try {
            await this.api('PUT', '/config/settings', { projects_root_path: value });
            if (this.settings) this.settings.projects_root_path = value;
            if (hint) hint.textContent = value ? '' : 'Folder creation is disabled while this is empty.';
            this.showToast('Success', value ? 'Projects root saved' : 'Projects root cleared', 'success');
        } catch (error) {
            this._showApiError(error);
        }
    }

    _renderPublicBaseURLHint() {
        const hint = document.getElementById('public-base-url-hint');
        if (!hint) return;
        const value = this.settings?.public_base_url || '';
        hint.textContent = value
            ? `Links look like ${value}/app/artifact/…`
            : 'Without it, agents are told there is no link that works outside this machine.';
    }

    async savePublicBaseURL() {
        const input = document.getElementById('public-base-url');
        if (!input) return;
        const value = input.value.trim();
        try {
            await this.api('PUT', '/config/settings', { public_base_url: value });
            // The server stores it normalized (no trailing slash): show that form.
            const settings = await this.api('GET', '/config/settings');
            this.settings = { ...(this.settings || {}), public_base_url: settings?.public_base_url || '' };
            input.value = this.settings.public_base_url;
            this._renderPublicBaseURLHint();
            this.showToast('Success', value ? 'Public base URL saved' : 'Public base URL cleared', 'success');
        } catch (error) {
            this._showApiError(error);
        }
    }

    _restoreProjectForm() {
        const saved = this._savedProjectForm;
        if (!saved) {
            this.hideModal();
            return;
        }

        // Re-render the project modal with a fake project object containing saved values
        const fakeProject = {
            id: saved.id,
            name: saved.name,
            path: saved.path,
            type: saved.type,
            backend: saved.backend || 'claude_code',
            backend_config: saved.backend_config || '',
            tool_policy: saved.tool_policy,
            ssh_host: { String: saved.ssh_host },
            ssh_port: { Int64: parseInt(saved.ssh_port) || 22 },
            ssh_user: { String: saved.ssh_user },
            ssh_auth_type: { String: saved.ssh_auth_type },
            has_credential: !!saved.ssh_credential
        };
        this._browseEditProjectId = saved.id;
        this.showProjectModal(fakeProject);

        // Restore the SSH credential field (not part of the project object display)
        setTimeout(() => {
            const credField = document.querySelector('#project-form textarea[name="ssh_credential"]');
            if (credField && saved.ssh_credential) {
                credField.value = saved.ssh_credential;
            }
        }, 10);

        this._savedProjectForm = null;
    }

    _escapeAttr(str) {
        // For a value inside a single-quoted JS string of an inline handler.
        return SafeHTML.jsString(str);
    }

    deleteProject(projectId) {
        showConfirmModal(
            'Delete project?',
            'The project will be permanently removed. This action cannot be undone.',
            async () => {
                try {
                    await this.api('DELETE', `/projects/${projectId}`);
                    this.hideModal();
                    this.showToast('Success', 'Project deleted', 'success');
                    if (this.currentView === 'project-detail') {
                        this._detailProject = null;
                        this.showView('projects');
                    } else {
                        this.loadProjects();
                    }
                } catch (error) {
                    this._showApiError(error);
                }
            },
            'Delete'
        );
    }

    // Auto-update version check
    setupVersionCheck() {
        this.appVersion = document.querySelector('meta[name="app-version"]')?.content || '';

        // Clear the update-applying flag — if we got here, the reload succeeded
        sessionStorage.removeItem('openpoet-update-applying');

        // Check for updates every 60 seconds
        setInterval(() => this.checkForUpdate(), 60000);

        // Check when page becomes visible (user returns to tab/app)
        document.addEventListener('visibilitychange', () => {
            if (document.visibilityState === 'visible') {
                this.checkForUpdate();
            }
        });
    }

    async checkForUpdate() {
        if (this._updateBannerShown || !this.appVersion) return;
        try {
            const resp = await fetch('/api/version');
            if (!resp.ok) return;
            const data = await resp.json();
            if (data.version && data.version !== this.appVersion) {
                this.showUpdateBanner();
            }
        } catch (e) {
            // Network error — ignore
        }
    }

    showUpdateBanner() {
        if (this._updateBannerShown || document.getElementById('update-banner')) return;
        this._updateBannerShown = true;

        const banner = document.createElement('div');
        banner.id = 'update-banner';
        banner.style.cssText = 'position:fixed;top:0;left:0;right:0;z-index:10000;background:linear-gradient(135deg,var(--color-gradient-start,#667eea),var(--color-gradient-end,#764ba2));color:#fff;padding:12px 20px;display:flex;align-items:center;justify-content:center;gap:12px;font-size:14px;font-weight:500;box-shadow:0 2px 12px rgba(0,0,0,0.3);';
        banner.innerHTML = `
            <span>New version available</span>
            <button id="update-btn" style="background:#fff;color:var(--color-gradient-end,#764ba2);border:none;padding:6px 16px;border-radius:6px;font-weight:600;cursor:pointer;font-size:13px;">Update</button>
            <button onclick="this.parentElement.remove()" style="background:transparent;color:#fff;border:1px solid rgba(255,255,255,0.4);padding:6px 12px;border-radius:6px;cursor:pointer;font-size:13px;">Later</button>
        `;
        document.body.prepend(banner);

        document.getElementById('update-btn').addEventListener('click', async () => {
            const btn = document.getElementById('update-btn');
            btn.textContent = 'Updating...';
            btn.disabled = true;
            btn.style.opacity = '0.7';

            try {
                // Mark that we're applying an update (prevents sw_updated re-trigger on reload)
                sessionStorage.setItem('openpoet-update-applying', '1');

                // 1. Clear all SW caches so stale HTML is never served
                const cacheNames = await caches.keys();
                await Promise.all(cacheNames.map(name => caches.delete(name)));

                // 2. If there's a waiting SW, tell it to activate now
                const reg = await navigator.serviceWorker.getRegistration();
                if (reg) {
                    if (reg.waiting) {
                        reg.waiting.postMessage({ type: 'skipWaiting' });
                        await new Promise(resolve => setTimeout(resolve, 300));
                    }
                    // Force check for new SW version
                    await reg.update().catch(() => {});
                }

                // 3. Reload — with caches cleared, browser fetches fresh HTML from server
                window.location.reload();
            } catch (e) {
                sessionStorage.removeItem('openpoet-update-applying');
                window.location.reload();
            }
        });
    }

    // Binary auto-update: check for new version
    async checkForBinaryUpdate() {
        const area = document.getElementById('update-status-area');
        if (area) area.textContent = 'Checking...';
        try {
            const status = await this.api('GET', '/update/check');
            this._renderBinaryUpdateStatus(status);
        } catch (e) {
            if (area) area.textContent = 'Check failed: ' + (e.message || 'network error');
        }
    }

    _renderBinaryUpdateStatus(status) {
        const area = document.getElementById('update-status-area');
        const btn = document.getElementById('apply-update-btn');
        if (!area) return;

        if (status.error) {
            area.innerHTML = `Current version: <strong>${this.escapeHtml(status.current_version || this.appVersion)}</strong><br><span style="color:var(--color-text-secondary);">${this.escapeHtml(status.error)}</span>`;
            if (btn) btn.style.display = 'none';
            return;
        }

        // Show version status (available or up to date)
        if (status.available) {
            area.innerHTML = `Update available: <strong>v${this.escapeHtml(status.latest_version)}</strong> (current: v${this.escapeHtml(status.current_version)})`;
            if (status.managed) {
                // Managed install — tell user how to update, no Apply button
                area.innerHTML += `<br>Installed via <strong>${this.escapeHtml(status.managed)}</strong>. Run <code>${this.escapeHtml(status.managed)} upgrade openpoet</code> to update.`;
                if (btn) btn.style.display = 'none';
            } else if (btn) {
                btn.style.display = 'inline-block';
                btn.textContent = `Update to v${status.latest_version}`;
            }
        } else {
            area.innerHTML = `Up to date: <strong>v${this.escapeHtml(status.current_version)}</strong>`;
            if (status.managed) {
                area.innerHTML += `<br><span style="color:var(--color-text-secondary);">Installed via ${this.escapeHtml(status.managed)}</span>`;
            }
            if (btn) btn.style.display = 'none';
        }

        if (status.checked_at) {
            area.innerHTML += `<br><span style="font-size:12px;color:var(--color-text-secondary);">Checked: ${new Date(status.checked_at).toLocaleString()}</span>`;
        }
    }

    // Binary auto-update: apply update
    async applyBinaryUpdate() {
        const btn = document.getElementById('apply-update-btn');
        if (btn) { btn.textContent = 'Updating...'; btn.disabled = true; }
        try {
            const resp = await this.api('POST', '/update/apply');
            if (resp.error === 'active_sessions') {
                if (confirm(`${resp.session_count} Claude Code session(s) are running. Update anyway?`)) {
                    const resp2 = await this.api('POST', '/update/apply', { force: true });
                    if (resp2.status === 'applied') {
                        this._waitForRestart(resp2.version);
                        return;
                    }
                }
                if (btn) { btn.textContent = 'Apply Update'; btn.disabled = false; }
                return;
            }
            if (resp.error === 'managed_install') {
                this.showToast('Update', resp.message, 'warning');
                if (btn) { btn.textContent = 'Apply Update'; btn.disabled = false; }
                return;
            }
            if (resp.status === 'applied') {
                this._waitForRestart(resp.version);
            } else if (resp.status === 'already_up_to_date') {
                this.showToast('Update', 'Already up to date', 'info');
                if (btn) { btn.textContent = 'Apply Update'; btn.disabled = false; }
            }
        } catch (e) {
            this.showToast('Error', e.message || 'Update failed', 'error');
            if (btn) { btn.textContent = 'Apply Update'; btn.disabled = false; }
        }
    }

    // Poll for server restart after binary update
    _waitForRestart(version) {
        const area = document.getElementById('update-status-area');
        if (area) area.innerHTML = `<strong>Restarting to v${this.escapeHtml(version || '')}...</strong>`;

        let attempts = 0;
        const poll = setInterval(async () => {
            attempts++;
            try {
                const resp = await fetch('/api/version');
                if (resp.ok) {
                    clearInterval(poll);
                    // Clear SW caches and reload to get fresh frontend assets
                    const cacheNames = await caches.keys();
                    await Promise.all(cacheNames.map(name => caches.delete(name)));
                    window.location.reload();
                }
            } catch (e) {
                // Server still restarting
            }
            if (attempts > 30) {
                clearInterval(poll);
                if (area) area.textContent = 'Restart taking longer than expected. Refresh manually.';
            }
        }, 1000);
    }

    // Show API error with special handling for rate limits (429)
    _showApiError(error) {
        if (error.status === 429) {
            let msg = error.message;
            if (error.retryAfter) {
                const secs = error.retryAfter;
                msg += secs < 60 ? ` Try again in ${secs}s.` : ` Try again in ${Math.ceil(secs / 60)} min.`;
            }
            this.showToast('Rate Limited', msg, 'warning');
        } else {
            this.showToast('Error', error.message || 'Request failed', 'error');
        }
    }

    // Toast notifications
    showToast(title, message, type = 'info', link = '') {
        // Only show toasts for errors and warnings
        if (type !== 'error' && type !== 'warning') return;

        const container = document.getElementById('toast-container');
        const toast = document.createElement('div');
        toast.className = `toast toast-${type}`;
        if (link) toast.style.cursor = 'pointer';
        toast.innerHTML = `
            <span class="toast-message"><strong>${this.escapeHtml(title)}</strong> ${this.escapeHtml(message)}</span>
            <button class="toast-close" onclick="event.stopPropagation(); this.parentElement.remove()">
                <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                    <line x1="18" y1="6" x2="6" y2="18"></line>
                    <line x1="6" y1="6" x2="18" y2="18"></line>
                </svg>
            </button>
        `;
        if (link) {
            toast.addEventListener('click', () => {
                toast.remove();
                window.notifBadge?._navigateToLink(link);
            });
        }
        container.appendChild(toast);

        setTimeout(() => toast.remove(), type === 'warning' ? 8000 : 5000);
    }

    // Session document card notifications (floating over terminal)
    _showSessionDocCard(data) {
        const container = document.getElementById('session-doc-cards');
        if (!container) return;

        const card = document.createElement('div');
        card.className = 'session-doc-card';
        if (data.doc_id) card.dataset.docId = data.doc_id;

        const title = this.escapeHtml(data.title || 'Document');
        card.innerHTML = `
            <div class="session-doc-card-icon">
                <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                    <path d="M14 2H6a2 2 0 00-2 2v16a2 2 0 002 2h12a2 2 0 002-2V8z"/>
                    <polyline points="14 2 14 8 20 8"/>
                    <line x1="9" y1="15" x2="15" y2="15"/>
                    <line x1="9" y1="11" x2="15" y2="11"/>
                </svg>
            </div>
            <div class="session-doc-card-info">
                <div class="session-doc-card-title">${title}</div>
            </div>
            <button class="session-doc-card-btn">View</button>
            <button class="session-doc-card-close" title="Dismiss">
                <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                    <line x1="18" y1="6" x2="6" y2="18"></line>
                    <line x1="6" y1="6" x2="18" y2="18"></line>
                </svg>
            </button>
        `;

        card.querySelector('.session-doc-card-btn').addEventListener('click', () => {
            if (window.docViewer && data.doc_id) {
                window.docViewer.open(data.doc_id);
            }
            this._dismissSessionDocCard(card);
        });

        card.querySelector('.session-doc-card-close').addEventListener('click', () => {
            this._dismissSessionDocCard(card);
        });

        container.appendChild(card);

        setTimeout(() => {
            if (card.parentNode) this._dismissSessionDocCard(card);
        }, 15000);
    }

    _dismissSessionDocCard(card) {
        card.classList.add('dismissing');
        card.addEventListener('animationend', () => card.remove(), { once: true });
    }

    // Utility
    // Escape for BOTH text and attribute contexts: the textContent -> innerHTML
    // trick this used to do does NOT escape the double quote, so interpolating
    // into an attribute truncated the value at the first `"` it contained.
    escapeHtml(text) {
        if (text === null || text === undefined) return '';
        return String(text)
            .replace(/&/g, '&amp;')
            .replace(/</g, '&lt;')
            .replace(/>/g, '&gt;')
            .replace(/"/g, '&quot;')
            .replace(/'/g, '&#39;');
    }

    formatTime(timestamp) {
        const date = new Date(timestamp);
        return date.toLocaleString();
    }

    formatElapsed(startTime) {
        const start = new Date(startTime);
        const now = new Date();
        const diffMs = now - start;
        const diffMin = Math.floor(diffMs / 60000);
        if (diffMin < 1) return '<1m';
        if (diffMin < 60) return `${diffMin}m`;
        const hours = Math.floor(diffMin / 60);
        const mins = diffMin % 60;
        if (hours < 24) return `${hours}h ${mins}m`;
        const days = Math.floor(hours / 24);
        return `${days}d ${hours % 24}h`;
    }

    formatTimeAgo(timestamp) {
        if (!timestamp) return '';
        const date = new Date(timestamp);
        if (isNaN(date.getTime())) return '';
        const now = new Date();
        const diffMs = now - date;
        const diffSec = Math.floor(diffMs / 1000);
        if (diffSec < 60) return `${diffSec}s ago`;
        const diffMin = Math.floor(diffSec / 60);
        if (diffMin < 60) return `${diffMin}m ago`;
        const hours = Math.floor(diffMin / 60);
        return `${hours}h ago`;
    }

    renderACPUsageStat(session) {
        const u = session.acp_usage;
        if (!u) return '';
        const model = u.current_model || 'unknown';
        const mult = u.model_multiplier || '?';
        const reqs = u.premium_requests || 0;
        const shortModel = model.replace('claude-', '').replace('gpt-', '');
        return `<span class="session-card-stat" title="Model: ${this.escapeHtml(model)} (${this.escapeHtml(mult)} premium)\nPremium requests: ${reqs}">
            <svg viewBox="0 0 24 24" width="12" height="12" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 2L2 7l10 5 10-5-10-5z"/><path d="M2 17l10 5 10-5"/><path d="M2 12l10 5 10-5"/></svg>
            ${reqs} req${reqs !== 1 ? 's' : ''} · ${this.escapeHtml(shortModel)} (${this.escapeHtml(mult)})
        </span>`;
    }

    formatTokens(count) {
        if (count >= 1000000) return (count / 1000000).toFixed(1) + 'M';
        if (count >= 1000) return (count / 1000).toFixed(1) + 'k';
        return count.toString();
    }

    truncateStr(str, maxLen) {
        if (!str || str.length <= maxLen) return str;
        return str.substring(0, maxLen - 1) + '\u2026';
    }

    // ==================== SESSION NAME TOOLTIP ====================

    _isTextTruncated(el) {
        if (el.scrollWidth > el.clientWidth) return true;
        // Check children too (for container divs with truncated child spans)
        for (const child of el.children) {
            if (child.scrollWidth > child.clientWidth) return true;
        }
        return false;
    }

    _showSessionTooltip(el, text) {
        if (!this._isTextTruncated(el)) return;

        const rect = el.getBoundingClientRect();
        const tooltip = this._tooltipEl;
        tooltip.textContent = text;

        // Position below the element, left-aligned
        tooltip.style.left = `${rect.left}px`;
        tooltip.style.top = `${rect.bottom + 6}px`;
        tooltip.classList.add('visible');

        // Clamp to viewport
        const tipRect = tooltip.getBoundingClientRect();
        if (tipRect.right > window.innerWidth - 8) {
            tooltip.style.left = `${window.innerWidth - tipRect.width - 8}px`;
        }
        if (tipRect.bottom > window.innerHeight - 8) {
            tooltip.style.top = `${rect.top - tipRect.height - 6}px`;
        }
    }

    _hideSessionTooltip() {
        this._tooltipEl.classList.remove('visible');
    }

    _showSessionPopup(el, text) {
        if (!this._isTextTruncated(el)) return;
        this._hideSessionPopup();

        const rect = el.getBoundingClientRect();

        const overlay = document.createElement('div');
        overlay.className = 'session-name-popup-overlay';
        overlay.addEventListener('click', () => this._hideSessionPopup());

        const popup = document.createElement('div');
        popup.className = 'session-name-popup';
        popup.textContent = text;

        document.body.appendChild(overlay);
        document.body.appendChild(popup);

        // Position centered above the element
        const popupRect = popup.getBoundingClientRect();
        let left = rect.left + (rect.width / 2) - (popupRect.width / 2);
        left = Math.max(16, Math.min(left, window.innerWidth - popupRect.width - 16));
        let top = rect.top - popupRect.height - 8;
        if (top < 16) top = rect.bottom + 8;

        popup.style.left = `${left}px`;
        popup.style.top = `${top}px`;

        this._activePopup = { overlay, popup };
    }

    _hideSessionPopup() {
        if (this._activePopup) {
            this._activePopup.overlay.remove();
            this._activePopup.popup.remove();
            this._activePopup = null;
        }
    }

    _attachSessionNameTooltip(el, fullText) {
        el.dataset.fullName = fullText;

        if (el._tooltipAttached) return;
        el._tooltipAttached = true;

        // Desktop: hover
        el.addEventListener('mouseenter', () => {
            this._showSessionTooltip(el, el.dataset.fullName);
        });
        el.addEventListener('mouseleave', () => this._hideSessionTooltip());

        // Mobile: long-press
        let pressTimer = null;
        el.addEventListener('touchstart', (e) => {
            pressTimer = setTimeout(() => {
                this._showSessionPopup(el, el.dataset.fullName);
                pressTimer = null;
            }, 500);
        }, { passive: true });
        el.addEventListener('touchend', () => {
            if (pressTimer) { clearTimeout(pressTimer); pressTimer = null; }
        });
        el.addEventListener('touchmove', () => {
            if (pressTimer) { clearTimeout(pressTimer); pressTimer = null; }
        });
    }

    // Event listeners
    setupEventListeners() {
        // Add project button
        document.getElementById('btn-add-project')?.addEventListener('click', () => {
            this.showProjectModal();
        });

        document.getElementById('btn-new-project-folder')?.addEventListener('click', () => {
            this.showScaffoldProjectModal();
        });

        // Config tabs
        document.querySelectorAll('.tab-btn').forEach(btn => {
            btn.addEventListener('click', () => {
                document.querySelectorAll('.tab-btn').forEach(b => b.classList.remove('active'));
                btn.classList.add('active');
                this.renderConfig();
                this._syncURLState();
            });
        });

        // Project detail back button
        document.getElementById('btn-back-projects')?.addEventListener('click', () => {
            this.showView('projects');
        });

        // Terminal back button
        document.getElementById('btn-back-sessions')?.addEventListener('click', () => {
            this.showView('sessions');
        });

        // Task menu dropdown
        const taskMenuBtn = document.getElementById('btn-task-menu');
        const taskMenuDropdown = document.getElementById('task-menu-dropdown');
        taskMenuBtn?.addEventListener('click', (e) => {
            e.stopPropagation();
            taskMenuDropdown?.classList.toggle('hidden');
        });
        // Close task menu on outside click
        document.addEventListener('click', () => {
            taskMenuDropdown?.classList.add('hidden');
        });
        taskMenuDropdown?.addEventListener('click', (e) => e.stopPropagation());

        // Task menu: View Task
        document.getElementById('task-menu-view')?.addEventListener('click', () => {
            taskMenuDropdown?.classList.add('hidden');
            const item = document.getElementById('task-menu-view');
            const projectId = parseInt(item.dataset.projectId, 10);
            const taskId = parseInt(item.dataset.taskId, 10);
            if (projectId && taskId) this.viewTaskDetail(projectId, taskId);
        });

        // Task menu: Link Task
        document.getElementById('task-menu-link')?.addEventListener('click', () => {
            taskMenuDropdown?.classList.add('hidden');
            const sessionId = window.terminalManager?.activeSessionId || this.currentSession;
            if (sessionId) this.showLinkTaskModal(sessionId);
        });

        // Task menu: Unlink Task
        document.getElementById('task-menu-unlink')?.addEventListener('click', () => {
            taskMenuDropdown?.classList.add('hidden');
            const sessionId = window.terminalManager?.activeSessionId || this.currentSession;
            if (!sessionId) return;
            showConfirmModal(
                'Unlink Task?',
                'The task will be unlinked from this session.',
                async () => {
                    try {
                        await this.api('POST', `/sessions/${sessionId}/unlink-task`);
                        this._updateLinkTaskButton(sessionId);
                        this.showToast('OK', 'Task unlinked', 'info');
                    } catch (err) {
                        this.showToast('Error', err.message || 'Failed to unlink', 'error');
                    }
                },
                'Unlink'
            );
        });

        // Task menu: New Task
        document.getElementById('task-menu-new')?.addEventListener('click', () => {
            taskMenuDropdown?.classList.add('hidden');
            const sessionId = window.terminalManager?.activeSessionId || this.currentSession;
            if (!sessionId) return;
            const tabData = this.openTabs.get(sessionId);
            if (tabData?.projectId) this.showTaskModal(tabData.projectId);
        });

        // Stop session button
        document.getElementById('btn-stop-session')?.addEventListener('click', () => {
            const activeSessionId = window.terminalManager?.activeSessionId || this.currentSession;
            if (activeSessionId) {
                this.stopSession(activeSessionId);
            }
        });

        // Modal overlay click to close
        document.getElementById('modal-overlay')?.addEventListener('click', (e) => {
            if (e.target.id === 'modal-overlay') {
                this.hideModal();
            }
        });

        // Keyboard shortcuts
        document.addEventListener('keydown', (e) => {
            if (e.key === 'Escape') {
                this.hideModal();
            }
        });
    }

    showSkillModal(skill = null) {
        const isEdit = !!skill;
        this._skillModalDirty = false;
        const content = `
            <form id="skill-form" oninput="app._skillModalDirty = true">
                <div class="form-group">
                    <label class="form-label">Name</label>
                    <input type="text" class="form-input" name="name" value="${this.escapeHtml(skill?.name || '')}" required
                        placeholder="e.g. coding-style, deploy-guide">
                </div>
                <div class="form-group">
                    <label class="form-label">Category <span style="opacity:0.5; font-weight:normal;">(optional)</span></label>
                    <input type="text" class="form-input" name="category" value="${this.escapeHtml(skill?.category || '')}"
                        placeholder="e.g. Python, Git, Deploy">
                </div>
                <div class="form-group">
                    <label class="form-label">
                        Content
                        <div class="skill-editor-tabs">
                            <button type="button" class="skill-tab active" onclick="app.switchSkillEditorTab('edit', this)">Edit</button>
                            <button type="button" class="skill-tab" onclick="app.switchSkillEditorTab('preview', this)">Preview</button>
                        </div>
                    </label>
                    <div id="skill-editor-edit">
                        <textarea class="form-textarea skill-content-editor" name="content" rows="14" required
                            placeholder="# Skill Title&#10;&#10;Write markdown instructions for Claude...">${this.escapeHtml(skill?.content || '')}</textarea>
                    </div>
                    <div id="skill-editor-preview" class="skill-preview-pane" style="display:none;"></div>
                </div>
                <div class="form-checkbox">
                    <input type="checkbox" name="enabled" ${skill?.enabled !== false ? 'checked' : ''}>
                    <label>Enabled</label>
                </div>
            </form>
        `;

        const actions = `
            <button class="btn btn-secondary" onclick="app.closeSkillModal()">Cancel</button>
            <button class="btn btn-primary" onclick="withLoading(this, () => app.saveSkill(${skill?.id || 'null'}))">${isEdit ? 'Save' : 'Create'}</button>
        `;

        this.showModal(isEdit ? 'Edit Skill' : 'New Skill', content, actions);
    }

    closeSkillModal() {
        if (this._skillModalDirty) {
            showConfirmModal(
                'Discard changes?',
                'You have unsaved changes. Do you want to discard them?',
                () => { this.hideModal(); },
                'Discard'
            );
            return;
        }
        this.hideModal();
    }

    switchSkillEditorTab(tab, btn) {
        const editPane = document.getElementById('skill-editor-edit');
        const previewPane = document.getElementById('skill-editor-preview');
        if (!editPane || !previewPane) return;

        // Update tab buttons
        btn.parentElement.querySelectorAll('.skill-tab').forEach(t => t.classList.remove('active'));
        btn.classList.add('active');

        if (tab === 'preview') {
            const content = document.querySelector('textarea[name="content"]')?.value || '';
            previewPane.innerHTML = this.renderMarkdownPreview(content);
            editPane.style.display = 'none';
            previewPane.style.display = 'block';
        } else {
            editPane.style.display = 'block';
            previewPane.style.display = 'none';
        }
    }

    renderMarkdownPreview(md) {
        // Simple markdown to HTML renderer
        let html = this.escapeHtml(md);
        // Headers
        html = html.replace(/^### (.+)$/gm, '<h3>$1</h3>');
        html = html.replace(/^## (.+)$/gm, '<h2>$1</h2>');
        html = html.replace(/^# (.+)$/gm, '<h1>$1</h1>');
        // Bold and italic
        html = html.replace(/\*\*(.+?)\*\*/g, '<strong>$1</strong>');
        html = html.replace(/\*(.+?)\*/g, '<em>$1</em>');
        // Code blocks
        html = html.replace(/```(\w*)\n([\s\S]*?)```/g, '<pre><code>$2</code></pre>');
        // Inline code
        html = html.replace(/`([^`]+)`/g, '<code>$1</code>');
        // Lists
        html = html.replace(/^- (.+)$/gm, '<li>$1</li>');
        html = html.replace(/(<li>.*<\/li>\n?)+/g, '<ul>$&</ul>');
        // Line breaks
        html = html.replace(/\n\n/g, '</p><p>');
        html = '<p>' + html + '</p>';
        return html;
    }

    async saveSkill(skillId) {
        const form = document.getElementById('skill-form');
        const name = form.querySelector('input[name="name"]').value.trim();
        const content = form.querySelector('textarea[name="content"]').value.trim();
        const category = form.querySelector('input[name="category"]').value.trim();

        if (!name) {
            this.showToast('Error', 'Name is required', 'error');
            return;
        }
        if (!content) {
            this.showToast('Error', 'Content is required', 'error');
            return;
        }
        if (/[/\\]/.test(name) || name.includes('..')) {
            this.showToast('Error', 'Name cannot contain / \\ or ..', 'error');
            return;
        }

        const data = {
            name,
            content,
            category,
            enabled: form.querySelector('input[name="enabled"]').checked
        };

        // Preserve sort_order if editing
        if (skillId) {
            const existing = this.skills.find(s => s.id === skillId);
            if (existing) data.sort_order = existing.sort_order;
        }

        try {
            if (skillId) {
                await this.api('PUT', `/config/skills/${skillId}`, data);
            } else {
                await this.api('POST', '/config/skills', data);
            }
            this._skillModalDirty = false;
            this.hideModal();
            this.showToast('Success', 'Skill saved', 'success');
            this.loadConfig();
        } catch (error) {
            this._showApiError(error);
        }
    }

    editSkill(skillId) {
        const skill = this.skills.find(s => s.id === skillId);
        if (skill) this.showSkillModal(skill);
    }

    deleteSkill(skillId) {
        showConfirmModal(
            'Delete skill?',
            'The skill will be permanently removed. This action cannot be undone.',
            async () => {
                try {
                    await this.api('DELETE', `/config/skills/${skillId}`);
                    this.showToast('Success', 'Skill deleted', 'success');
                    this.loadConfig();
                } catch (error) {
                    this._showApiError(error);
                }
            },
            'Delete'
        );
    }

    async toggleSkill(skillId, enabled) {
        const skill = this.skills.find(s => s.id === skillId);
        if (!skill) return;
        try {
            await this.api('PUT', `/config/skills/${skillId}`, { ...skill, enabled });
            this.showToast('Success', enabled ? 'Skill enabled' : 'Skill disabled', 'success');
        } catch (error) {
            this._showApiError(error);
            // Revert checkbox
            this.loadConfig();
        }
    }

    async duplicateSkill(skillId) {
        try {
            await this.api('POST', `/config/skills/${skillId}/duplicate`);
            this.showToast('Success', 'Skill duplicated', 'success');
            this.loadConfig();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async syncAllConfig() {
        try {
            this.showToast('Info', 'Syncing skills to all projects...', 'info');
            await this.api('POST', '/config/sync-all');
            this.showToast('Success', 'Skills synced to all projects', 'success');
            this.loadConfig();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async exportSkills() {
        try {
            const skills = await this.api('GET', '/config/skills/export');
            const blob = new Blob([JSON.stringify(skills, null, 2)], { type: 'application/json' });
            const url = URL.createObjectURL(blob);
            const a = document.createElement('a');
            a.href = url;
            a.download = 'openpoet-skills.json';
            a.click();
            URL.revokeObjectURL(url);
            this.showToast('Success', 'Skills exported', 'success');
        } catch (error) {
            this._showApiError(error);
        }
    }

    importSkillsDialog() {
        const input = document.createElement('input');
        input.type = 'file';
        input.accept = '.json';
        input.onchange = async (e) => {
            const file = e.target.files[0];
            if (!file) return;
            try {
                const text = await file.text();
                const skills = JSON.parse(text);
                const result = await this.api('POST', '/config/skills/import', skills);
                this.showToast('Success', `Imported ${result.imported} skills (${result.skipped} skipped)`, 'success');
                this.loadConfig();
            } catch (error) {
                this.showToast('Error', error.message || 'Invalid JSON file', 'error');
            }
        };
        input.click();
    }

    async showSkillVersions(skillId) {
        try {
            const versions = await this.api('GET', `/config/skills/${skillId}/versions`);
            const skill = this.skills.find(s => s.id === skillId);
            if (!versions.length) {
                this.showToast('Info', 'No version history yet', 'info');
                return;
            }

            const content = `
                <div class="skill-versions-list">
                    ${versions.map(v => `
                        <div class="skill-version-item">
                            <div class="skill-version-info">
                                <strong>v${v.version}</strong> - ${this.escapeHtml(v.name)}
                                <div class="skill-version-date">${new Date(v.created_at).toLocaleString()}</div>
                                <pre class="skill-preview" style="margin-top: 4px;">${this.escapeHtml(v.content.substring(0, 150))}${v.content.length > 150 ? '...' : ''}</pre>
                            </div>
                            <button class="btn btn-secondary btn-sm" onclick="app.restoreSkillVersion(${skillId}, ${v.id})">Restore</button>
                        </div>
                    `).join('')}
                </div>
            `;

            this.showModal(`Version History: ${this.escapeHtml(skill?.name || '')}`, content, `
                <button class="btn btn-secondary" onclick="app.hideModal()">Close</button>
            `);
        } catch (error) {
            this._showApiError(error);
        }
    }

    restoreSkillVersion(skillId, versionId) {
        showConfirmModal(
            'Restore version?',
            'The current content will be saved as a new version before restoring.',
            async () => {
                try {
                    await this.api('POST', `/config/skills/${skillId}/versions/${versionId}/restore`);
                    this.hideModal();
                    this.showToast('Success', 'Version restored', 'success');
                    this.loadConfig();
                } catch (error) {
                    this._showApiError(error);
                }
            },
            'Restore'
        );
    }

    showMCPModal(mcp = null) {
        const isEdit = !!mcp;
        const content = `
            <form id="mcp-form">
                <div class="form-group">
                    <label class="form-label">Name</label>
                    <input type="text" class="form-input" name="name" value="${this.escapeHtml(mcp?.name || '')}" required>
                </div>
                <div class="form-group">
                    <label class="form-label">Command</label>
                    <input type="text" class="form-input" name="command" value="${this.escapeHtml(mcp?.command || '')}" required>
                </div>
                <div class="form-group">
                    <label class="form-label">Arguments (JSON array)</label>
                    <input type="text" class="form-input" name="args" value="${this.escapeHtml(mcp?.args || '[]')}">
                </div>
                <div class="form-group">
                    <label class="form-label">Environment (JSON object)</label>
                    <input type="text" class="form-input" name="env" value="${this.escapeHtml(mcp?.env || '{}')}">
                </div>
                <details class="form-group" ${mcp?.command_windows ? 'open' : ''}>
                    <summary class="form-label" style="cursor: pointer;">Windows variant (optional)</summary>
                    <small style="display: block; margin: 6px 0 10px; font-size: 12px; color: var(--color-text-secondary, #999);">A global server reaches every project, but a command is an absolute path on one OS. Fill this in to serve Windows hosts under the same server name; leave it empty and the command above is used everywhere.</small>
                    <div class="form-group">
                        <label class="form-label">Command on Windows</label>
                        <input type="text" class="form-input" name="command_windows" value="${this.escapeHtml(mcp?.command_windows || '')}" placeholder="e.g. node">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Arguments on Windows (JSON array)</label>
                        <input type="text" class="form-input" name="args_windows" value="${this.escapeHtml(mcp?.args_windows || '')}" placeholder="empty = same as above">
                    </div>
                    <div class="form-group">
                        <label class="form-label">Environment on Windows (JSON object)</label>
                        <input type="text" class="form-input" name="env_windows" value="${this.escapeHtml(mcp?.env_windows || '')}" placeholder="empty = same as above">
                    </div>
                </details>
                <div class="form-checkbox">
                    <input type="checkbox" name="enabled" ${mcp?.enabled !== false ? 'checked' : ''}>
                    <label>Enabled</label>
                </div>
            </form>
        `;

        const actions = `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button class="btn btn-primary" onclick="withLoading(this, () => app.saveMCP(${mcp?.id || 'null'}))">${isEdit ? 'Save' : 'Create'}</button>
        `;

        this.showModal(isEdit ? 'Edit MCP Server' : 'New MCP Server', content, actions);
    }

    async saveMCP(mcpId) {
        const form = document.getElementById('mcp-form');
        const data = {
            name: form.querySelector('input[name="name"]').value,
            command: form.querySelector('input[name="command"]').value,
            args: form.querySelector('input[name="args"]').value,
            env: form.querySelector('input[name="env"]').value,
            command_windows: form.querySelector('input[name="command_windows"]').value.trim(),
            args_windows: form.querySelector('input[name="args_windows"]').value.trim(),
            env_windows: form.querySelector('input[name="env_windows"]').value.trim(),
            enabled: form.querySelector('input[name="enabled"]').checked
        };

        try {
            if (mcpId) {
                await this.api('PUT', `/config/mcps/${mcpId}`, data);
            } else {
                await this.api('POST', '/config/mcps', data);
            }
            this.hideModal();
            this.showToast('Success', 'MCP server saved', 'success');
            this.loadConfig();
        } catch (error) {
            this._showApiError(error);
        }
    }

    editMCP(mcpId) {
        const mcp = this.mcpServers.find(m => m.id === mcpId);
        if (mcp) this.showMCPModal(mcp);
    }

    deleteMCP(mcpId) {
        showConfirmModal(
            'Delete MCP server?',
            'The MCP server will be permanently removed.',
            async () => {
                try {
                    await this.api('DELETE', `/config/mcps/${mcpId}`);
                    this.showToast('Success', 'MCP server deleted', 'success');
                    this.loadConfig();
                } catch (error) {
                    this._showApiError(error);
                }
            },
            'Delete'
        );
    }

    // ============ AI Providers Config ============

    renderAIProvidersConfig() {
        const configs = this.aiConfigs || [];
        const assignments = this.aiConfigAssignments || {};

        const providerLabels = {
            'gosdk': 'Agent SDK (Claude CLI)',
            'apikey': 'Anthropic API Key',
            'ollama': 'Ollama (Direct)',
            'ollama-sdk': 'Ollama (via CLI)',
			'openai_oauth': 'OpenAI ChatGPT OAuth',
        };

        const slotLabels = {
            'ai_chat': 'Chat',
            'ai_background': 'Background',
            'claude_session': 'Sessions'
        };

        // Build badge list for each config
        const configBadges = {};
        for (const [slot, configId] of Object.entries(assignments)) {
            if (configId) {
                if (!configBadges[configId]) configBadges[configId] = [];
                configBadges[configId].push(slotLabels[slot] || slot);
            }
        }

        let cardsHtml = '';
        if (configs.length === 0) {
            cardsHtml = `<div class="empty-state" style="padding:40px 20px;text-align:center">
                <div style="font-size:2rem;margin-bottom:8px">🤖</div>
                <h3>No AI configurations yet</h3>
                <p style="color:var(--color-text-secondary);margin-bottom:16px">Create your first configuration to assign different providers and models to different tasks.</p>
                <button class="btn btn-primary" onclick="app.showAIConfigModal()">Add Configuration</button>
            </div>`;
        } else {
            cardsHtml = `<div class="card-grid">${configs.map(c => {
                const badges = (configBadges[c.id] || []).map(b =>
                    `<span style="display:inline-block;background:var(--color-primary);color:#fff;padding:2px 6px;border-radius:4px;font-size:11px;margin-right:4px">${b}</span>`
                ).join('');
                return `<div class="card">
                    <div class="card-header" style="display:flex;justify-content:space-between;align-items:center">
                        <div>
                            <div class="card-title">${this.escapeHtml(c.name)}</div>
                            <div style="margin-top:4px">${badges}</div>
                        </div>
                        <span style="font-size:12px;padding:2px 8px;border-radius:4px;background:var(--color-surface-hover);color:var(--color-text-secondary)">${this.escapeHtml(providerLabels[c.provider_type] || c.provider_type)}</span>
                    </div>
                    <div class="card-body" style="font-size:13px;color:var(--color-text-secondary)">
                        ${c.model ? `<div><strong>Model:</strong> ${this.escapeHtml(c.model)}</div>` : ''}
                        ${c.base_url && (c.provider_type === 'ollama' || c.provider_type === 'ollama-sdk') ? `<div><strong>URL:</strong> ${this.escapeHtml(c.base_url)}</div>` : ''}
						${c.provider_type === 'openai_oauth'
							? `<div><strong>OAuth:</strong> ${c.api_key_preview ? '<span style="color:var(--color-success)">Connected</span>' : '<span style="color:var(--color-warning)">Authentication required</span>'}</div>`
							: (c.api_key_preview && c.provider_type !== 'gosdk' ? `<div><strong>Key:</strong> ${this.escapeHtml(c.api_key_preview)}</div>` : '')}
                    </div>
                    <div class="card-actions">
						${c.provider_type === 'openai_oauth' ? `
							<button class="btn btn-primary btn-sm" onclick="app.connectOpenAIOAuth(${c.id})">${c.api_key_preview ? 'Reconnect' : 'Connect'}</button>
							${c.api_key_preview ? `<button class="btn btn-secondary btn-sm" onclick="app.disconnectOpenAIOAuth(${c.id})">Disconnect</button>` : ''}
						` : ''}
                        <button class="btn btn-secondary btn-sm" onclick="app.showAIConfigModal(${c.id})">Edit</button>
                        <button class="btn btn-danger-outline btn-sm" onclick="app.deleteAIConfig(${c.id})">Delete</button>
                    </div>
                </div>`;
            }).join('')}</div>`;
        }

        // Assignments section
        const configOptions = configs.map(c =>
            `<option value="${c.id}">${this.escapeHtml(c.name)} (${this.escapeHtml(providerLabels[c.provider_type] || c.provider_type)})</option>`
        ).join('');

        const slots = [
            { key: 'ai_chat', label: 'AI Chat', desc: 'Interactive assistant conversations' },
            { key: 'ai_background', label: 'AI Background', desc: 'Session evaluation, task suggestions, skill generation/validation' },
            { key: 'claude_session', label: 'Claude Code Sessions', desc: 'Terminal sessions (env vars injected)' }
        ];

        const assignmentsHtml = slots.map(s => `
            <div class="form-group">
                <label class="form-label">${s.label} <span style="font-weight:normal;color:var(--color-text-secondary);font-size:12px">— ${s.desc}</span></label>
                <select class="form-input" id="assign-${s.key}">
                    <option value="">Auto-detect</option>
                    ${configOptions}
                </select>
            </div>
        `).join('');

        const html = `
            <div style="display:flex;align-items:center;justify-content:space-between;margin-bottom:16px">
                <h3 style="margin:0">Configurations</h3>
                ${configs.length > 0 ? '<button class="btn btn-primary btn-sm" onclick="app.showAIConfigModal()">Add Configuration</button>' : ''}
            </div>
            ${cardsHtml}
            <div class="card" style="margin-top:24px">
                <div class="card-header">
                    <div class="card-title">Slot Assignments</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom:12px;color:var(--color-text-secondary);font-size:13px">
                        Assign which configuration to use for each type of AI operation. Unassigned slots use auto-detect.
                    </p>
                    ${assignmentsHtml}
                    <button class="btn btn-primary btn-sm" onclick="app.saveAIConfigAssignments()">Save Assignments</button>
                </div>
            </div>
        `;

        // Populate select values after render
        setTimeout(() => {
            for (const s of slots) {
                const sel = document.getElementById(`assign-${s.key}`);
                if (sel) {
                    const val = assignments[s.key];
                    sel.value = val ? String(val) : '';
                }
            }
        }, 0);

        return html;
    }

    showAIConfigModal(configId = null) {
        const config = configId ? (this.aiConfigs || []).find(c => c.id === configId) : null;
        const isEdit = !!config;

        const content = `
            <form id="ai-config-form">
                <div class="form-group">
                    <label class="form-label">Name</label>
                    <input type="text" class="form-input" name="name" placeholder="e.g. Fast, Smart, Ollama Dev" required>
                </div>
                <div class="form-group">
                    <label class="form-label">Provider Type</label>
                    <select class="form-input" name="provider_type" onchange="app.onAIConfigProviderChange()">
                        <option value="gosdk">Agent SDK (Claude CLI)</option>
                        <option value="apikey">Anthropic API Key</option>
                        <option value="ollama">Ollama (Direct API)</option>
                        <option value="ollama-sdk">Ollama (via Claude CLI)</option>
						<option value="openai_oauth">OpenAI ChatGPT OAuth (Claude Code)</option>
                    </select>
                </div>
                <div class="form-group" id="ai-config-apikey-group">
                    <label class="form-label">API Key</label>
                    <input type="password" class="form-input" name="api_key"
                        placeholder="${this.escapeHtml(config?.api_key_preview || 'Enter API key...')}">
                    ${isEdit ? '<small style="color:var(--color-text-secondary)">Leave empty to keep existing key</small>' : ''}
                </div>
                <div class="form-group" id="ai-config-model-group">
                    <label class="form-label">Model</label>
                    <input type="text" class="form-input" name="model"
                        placeholder="e.g. claude-sonnet-5-5" list="ai-model-suggestions">
                    <datalist id="ai-model-suggestions">
                        <option value="claude-haiku-5-5">
                        <option value="claude-sonnet-5-5">
                        <option value="claude-opus-5-5">
                        <option value="claude-fable-5-1">
                    </datalist>
                </div>
                <div class="form-group" id="ai-config-baseurl-group" style="display:none">
                    <label class="form-label">Base URL</label>
                    <input type="text" class="form-input" name="base_url" placeholder="http://localhost:11434">
                </div>
                <div id="ai-config-test-result" style="margin-top:4px;font-size:12px;min-height:20px"></div>
            </form>`;

        const actions = `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button class="btn btn-secondary" id="ai-config-test-btn" data-config-id="${configId || ''}" onclick="app.testAIConfig()">Test</button>
            <button class="btn btn-primary" onclick="app.saveAIConfig(${configId || 'null'})">${isEdit ? 'Save' : 'Create'}</button>`;

        this.showModal(isEdit ? 'Edit AI Configuration' : 'New AI Configuration', content, actions);

        // Populate form with existing values
        setTimeout(() => {
            const form = document.getElementById('ai-config-form');
            if (!form) return;
            if (config) {
                form.querySelector('[name="name"]').value = config.name;
                form.querySelector('[name="provider_type"]').value = config.provider_type;
                form.querySelector('[name="model"]').value = config.model || '';
                form.querySelector('[name="base_url"]').value = config.base_url || '';
            }
            this.onAIConfigProviderChange();
        }, 0);
    }

    onAIConfigProviderChange() {
        const form = document.getElementById('ai-config-form');
        if (!form) return;
        const type = form.querySelector('[name="provider_type"]').value;

        const apiKeyGroup = document.getElementById('ai-config-apikey-group');
        const baseUrlGroup = document.getElementById('ai-config-baseurl-group');
		const testButton = document.getElementById('ai-config-test-btn');
		const modelInput = form.querySelector('[name="model"]');

        // Show/hide fields based on provider type
        if (type === 'apikey') {
            apiKeyGroup.style.display = '';
            baseUrlGroup.style.display = 'none';
        } else if (type === 'ollama' || type === 'ollama-sdk') {
            apiKeyGroup.style.display = '';
            baseUrlGroup.style.display = '';
        } else {
            apiKeyGroup.style.display = 'none';
            baseUrlGroup.style.display = 'none';
        }
		if (testButton) testButton.style.display = type === 'openai_oauth' ? 'none' : '';
		if (modelInput) {
			modelInput.placeholder = type === 'openai_oauth' ? 'e.g. gpt-5.6-sol[1m]' : 'e.g. claude-sonnet-5-5';
		}
    }

    async testAIConfig() {
        const form = document.getElementById('ai-config-form');
        const resultEl = document.getElementById('ai-config-test-result');
        const btn = document.getElementById('ai-config-test-btn');
        if (!form || !resultEl) return;

        const provider_type = form.querySelector('[name="provider_type"]').value;
        const api_key = form.querySelector('[name="api_key"]').value;
        const model = form.querySelector('[name="model"]').value.trim();
        const base_url = form.querySelector('[name="base_url"]').value.trim();
        const config_id = btn.dataset.configId ? parseInt(btn.dataset.configId) : null;

        btn.disabled = true;
        resultEl.innerHTML = '<span style="color:var(--color-text-secondary)">Testing...</span>';

        try {
            const payload = { provider_type, api_key, model, base_url };
            if (config_id && !api_key) payload.config_id = config_id;
            const data = await this.api('POST', '/ai/test-connection', payload);
            if (data.error) {
                resultEl.innerHTML = `<span style="color:var(--color-danger)">${this.escapeHtml(data.error)}</span>`;
            } else if (data.configured) {
                const info = data.model ? ` (${this.escapeHtml(data.model)})` : '';
                resultEl.innerHTML = `<span style="color:var(--color-success)">Connected${info}</span>`;
            } else {
                resultEl.innerHTML = '<span style="color:var(--color-danger)">Not configured</span>';
            }
        } catch (e) {
            resultEl.innerHTML = `<span style="color:var(--color-danger)">${this.escapeHtml(e.message)}</span>`;
        } finally {
            btn.disabled = false;
        }
    }

    async saveAIConfig(configId) {
        const form = document.getElementById('ai-config-form');
        if (!form) return;

        const name = form.querySelector('[name="name"]').value.trim();
        const provider_type = form.querySelector('[name="provider_type"]').value;
        const api_key = form.querySelector('[name="api_key"]').value;
        const model = form.querySelector('[name="model"]').value.trim();
        const base_url = form.querySelector('[name="base_url"]').value.trim();

        if (!name) {
            this.showToast('Error', 'Name is required', 'error');
            return;
        }

        const data = { name, provider_type, api_key, model, base_url };

        try {
			let saved;
            if (configId) {
				saved = await this.api('PUT', `/config/ai-configs/${configId}`, data);
            } else {
				saved = await this.api('POST', '/config/ai-configs', data);
            }
            this.hideModal();
			await this.loadConfig();
			if (provider_type === 'openai_oauth' && !configId && saved?.id) {
				await this.connectOpenAIOAuth(saved.id);
			}
        } catch (error) {
            this._showApiError(error);
        }
    }

	async connectOpenAIOAuth(configId) {
		try {
			const status = await this.api('GET', `/config/ai-configs/${configId}/openai-oauth`);
			if (!status.helper_available) {
				this.showToast('OAuth helper unavailable', status.helper_error || 'claude-code-proxy was not found', 'error');
				return;
			}
			const login = await this.api('POST', `/config/ai-configs/${configId}/openai-oauth/start`, {});
			this._showOpenAIOAuthModal(login);
		} catch (error) {
			this._showApiError(error);
		}
	}

	_showOpenAIOAuthModal(login) {
		const content = `
			<div id="openai-oauth-content">
				<p>Open the OpenAI verification page and enter this one-time code. OpenPoet will never read your existing Codex login.</p>
				<div style="display:flex;gap:8px;align-items:center;margin:16px 0;">
					<code id="openai-oauth-code" style="font-size:1.4rem;padding:10px 14px;background:var(--color-surface-hover);border-radius:6px;letter-spacing:1px;">${this.escapeHtml(login.user_code || 'Loading…')}</code>
					<button class="btn btn-secondary btn-sm" onclick="app.copyOpenAIOAuthCode()">Copy code</button>
				</div>
				<a id="openai-oauth-link" class="btn btn-primary" href="${this.escapeHtml(login.verification_url || '#')}" target="_blank" rel="noopener noreferrer">Open OpenAI authentication</a>
				<div id="openai-oauth-result" style="margin-top:16px;color:var(--color-text-secondary)">Waiting for manual authorization…</div>
			</div>`;
		const actions = `
			<button class="btn btn-secondary" onclick="app.cancelOpenAIOAuth('${login.id}')">Cancel</button>
			<button class="btn btn-secondary" onclick="app.hideModal()">Close</button>`;
		this.showModal('Connect OpenAI ChatGPT', content, actions);
		if (this._openAIOAuthPoll) clearInterval(this._openAIOAuthPoll);
		this._openAIOAuthPoll = setInterval(() => this._pollOpenAIOAuth(login.id), 1500);
		this._pollOpenAIOAuth(login.id);
	}

	async _pollOpenAIOAuth(loginId) {
		try {
			const login = await this.api('GET', `/config/openai-oauth-logins/${loginId}`);
			const code = document.getElementById('openai-oauth-code');
			const link = document.getElementById('openai-oauth-link');
			const result = document.getElementById('openai-oauth-result');
			if (code && login.user_code) code.textContent = login.user_code;
			if (link && login.verification_url) link.href = SafeHTML.webURL(login.verification_url) || '#';
			if (!result) return;
			if (login.status === 'succeeded') {
				clearInterval(this._openAIOAuthPoll);
				this._openAIOAuthPoll = null;
				result.innerHTML = '<span style="color:var(--color-success)">Connected. The OAuth credential is encrypted in OpenPoet.</span>';
				await this.loadConfig();
			} else if (login.status === 'failed' || login.status === 'canceled') {
				clearInterval(this._openAIOAuthPoll);
				this._openAIOAuthPoll = null;
				result.innerHTML = `<span style="color:var(--color-danger)">${this.escapeHtml(login.error || login.status)}</span>`;
			}
		} catch (error) {
			if (this._openAIOAuthPoll) clearInterval(this._openAIOAuthPoll);
			this._openAIOAuthPoll = null;
		}
	}

	copyOpenAIOAuthCode() {
		const code = document.getElementById('openai-oauth-code')?.textContent || '';
		if (code && navigator.clipboard) navigator.clipboard.writeText(code);
	}

	async cancelOpenAIOAuth(loginId) {
		try { await this.api('POST', `/config/openai-oauth-logins/${loginId}/cancel`, {}); } catch (_) {}
		this.hideModal();
	}

	disconnectOpenAIOAuth(configId) {
		showConfirmModal(
			'Disconnect OpenAI OAuth?',
			'The OpenPoet-owned OAuth credential will be removed. Your Codex login is not affected.',
			async () => {
				try {
					await this.api('DELETE', `/config/ai-configs/${configId}/openai-oauth`);
					await this.loadConfig();
					this.showToast('Disconnected', 'OpenAI OAuth credential removed from OpenPoet', 'success');
				} catch (error) {
					this._showApiError(error);
				}
			},
			'Disconnect'
		);
	}

    deleteAIConfig(configId) {
        showConfirmModal(
            'Delete AI configuration?',
            'The configuration will be permanently removed. Any slots using it will fall back to auto-detect.',
            async () => {
                try {
                    await this.api('DELETE', `/config/ai-configs/${configId}`);
                    this.loadConfig();
                } catch (error) {
                    this._showApiError(error);
                }
            },
            'Delete'
        );
    }

    async saveAIConfigAssignments() {
        const slots = ['ai_chat', 'ai_background', 'claude_session'];
        const data = {};
        for (const slot of slots) {
            const sel = document.getElementById(`assign-${slot}`);
            if (sel) {
                const val = sel.value;
                data[slot] = val ? parseInt(val, 10) : null;
            }
        }

        try {
            await this.api('PUT', '/config/ai-config-assignments', data);
            this.showToast('Success', 'Assignments saved', 'success');
            this.loadConfig();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async saveTaskAutoUpdate(enabled) {
        try {
            await this.api('PUT', '/config/settings', {
                task_auto_update_enabled: enabled ? 'true' : 'false'
            });
            this.showToast('Success', `Task auto-update ${enabled ? 'enabled' : 'disabled'}`, 'success');
        } catch (error) {
            this._showApiError(error);
        }
    }

    async saveTaskAutoApproveVerification(enabled) {
        try {
            await this.api('PUT', '/config/settings', {
                task_auto_approve_verification_enabled: enabled ? 'true' : 'false'
            });
            if (this.settings) {
                this.settings.task_auto_approve_verification_enabled = enabled ? 'true' : 'false';
            }
            this.showToast('Success', `Task verification auto-approval ${enabled ? 'enabled' : 'disabled'}`, 'success');
        } catch (error) {
            this._showApiError(error);
        }
    }

    async toggleMCP(mcpId, enabled) {
        const mcp = this.mcpServers.find(m => m.id === mcpId);
        if (mcp) {
            await this.api('PUT', `/config/mcps/${mcpId}`, { ...mcp, enabled });
        }
    }

    // Global session defaults: the model and effort a session gets when
    // neither the request nor its project names one.
    _renderSessionDefaultsCard() {
        const settings = this.settings || {};
        const rows = [
            { backend: 'claude_code', label: 'Claude Code', harness: 'claude_code', effort: true },
            { backend: 'codex', label: 'Codex', harness: 'codex', effort: true },
            { backend: 'opencode', label: 'OpenCode', harness: 'opencode', effort: false },
            { backend: 'antigravity', label: 'Antigravity', harness: 'antigravity', effort: true },
        ];
        const body = rows.map(row => `
            <div class="session-defaults-row">
                <div class="session-defaults-backend">${row.label}</div>
                <div class="form-group">
                    <label class="form-label">Model</label>
                    ${this._modelPickerHTML(`default_model_${row.backend}`, settings[`default_model_${row.backend}`] || '', 'Not set', row.harness, { allowDefault: false })}
                </div>
                ${row.effort ? `
                <div class="form-group">
                    <label class="form-label">Effort</label>
                    ${this._effortSelectHTML(`default_effort_${row.backend}`, settings[`default_effort_${row.backend}`] || '', row.harness, `default_model_${row.backend}`, { allowDefault: false, backend: row.backend, emptyLabel: 'Not set' })}
                </div>` : ''}
            </div>`).join('');
        return `
            <div class="card" style="margin-bottom: 16px;">
                <div class="card-header">
                    <div class="card-title">Session Model &amp; Effort</div>
                </div>
                <div class="card-body">
                    <p style="margin-bottom: 12px; color: var(--color-text-secondary, #999); font-size: 13px;">
                        Every session runs an explicit model and effort: the one its start request names, else the project's, else these global defaults.
                        A session with none of them is refused — it never falls back to the CLI account's default.
                    </p>
                    <form id="session-defaults-form" onsubmit="return false">${body}</form>
                    <button class="btn btn-primary btn-sm" onclick="withLoading(this, () => app.saveSessionDefaults())">Save</button>
                </div>
            </div>`;
    }

    async saveSessionDefaults() {
        const form = document.getElementById('session-defaults-form');
        if (!form) return;
        const formData = new FormData(form);
        const values = {};
        for (const key of ['default_model_claude_code', 'default_effort_claude_code', 'default_model_codex', 'default_effort_codex', 'default_model_opencode']) {
            values[key] = this._trimFormValue(formData, key);
        }
        try {
            await this.api('PUT', '/config/settings', values);
            this.settings = { ...(this.settings || {}), ...values };
            this._loadRuntimeDefaults(true);
            this.showToast('Success', 'Session defaults saved', 'success');
        } catch (error) {
            this._showApiError(error);
        }
    }

    async saveTaskAutoEval(enabled) {
        try {
            await this.api('PUT', '/config/settings', {
                task_auto_eval_enabled: enabled ? 'true' : 'false'
            });
            this.showToast('Success', `Task auto-evaluation ${enabled ? 'enabled' : 'disabled'}`, 'success');
        } catch (error) {
            this._showApiError(error);
        }
    }

    updateWhisperModels() {
        const provider = document.getElementById('whisper-provider')?.value;
        const modelSelect = document.getElementById('whisper-model');
        if (!modelSelect) return;

        const models = {
            openai: [
                { value: 'gpt-4o-mini-transcribe', label: 'GPT-4o Mini Transcribe (Recommended)' },
                { value: 'gpt-4o-transcribe', label: 'GPT-4o Transcribe (Best quality)' },
                { value: 'whisper-1', label: 'Whisper-1 (Legacy)' },
            ],
            groq: [
                { value: 'whisper-large-v3-turbo', label: 'Whisper Large v3 Turbo (Default)' },
                { value: 'whisper-large-v3', label: 'Whisper Large v3 (Most accurate)' },
                { value: 'distil-whisper-large-v3-en', label: 'Distil Whisper EN (English only, fastest)' },
            ]
        };

        const options = models[provider] || models.openai;
        modelSelect.innerHTML = options.map(m =>
            `<option value="${m.value}">${m.label}</option>`
        ).join('');

        // Restore saved model if it matches this provider
        if (this.settings?.whisper_model) {
            const saved = this.settings.whisper_model;
            if ([...modelSelect.options].some(o => o.value === saved)) {
                modelSelect.value = saved;
            }
        }
    }

    async saveWhisperSettings() {
        const provider = document.getElementById('whisper-provider').value;
        const model = document.getElementById('whisper-model').value;
        const openaiKey = document.getElementById('openai-key').value;
        const groqKey = document.getElementById('groq-key').value;

        const settings = {
            whisper_provider: provider,
            whisper_model: model,
        };
        if (openaiKey) settings.openai_api_key = openaiKey;
        if (groqKey) settings.groq_api_key = groqKey;

        try {
            await this.api('PUT', '/config/settings', settings);
            this.showToast('Success', 'Settings saved', 'success');
        } catch (error) {
            this._showApiError(error);
        }
    }

    async saveMCPHTTPSettings() {
        const enabled = document.getElementById('mcp-http-enabled')?.checked;
        try {
            await this.api('PUT', '/config/settings', {
                mcp_http_enabled: enabled ? 'true' : 'false'
            });
            this.showToast('Success', 'MCP HTTP settings saved. Restart required.', 'success');
        } catch (error) {
            this._showApiError(error);
        }
    }

    async loadMCPAPIKeyStatus() {
        try {
            const data = await this.api('GET', '/config/mcp-api-key/status');
            const el = document.getElementById('mcp-api-key-status');
            if (el) {
                el.textContent = data.exists ? `Active: ${data.prefix}` : 'No key configured';
                el.style.color = data.exists ? 'var(--color-success)' : 'var(--color-text-muted)';
            }
        } catch (e) { /* ignore */ }
    }

    async generateMCPAPIKey() {
        try {
            const data = await this.api('POST', '/config/mcp-api-key/generate');
            this.showToast('API Key Generated', `Key: ${data.key}`, 'success');
            this.loadMCPAPIKeyStatus();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async revokeMCPAPIKey() {
        try {
            await this.api('DELETE', '/config/mcp-api-key');
            this.showToast('Success', 'API key revoked', 'success');
            this.loadMCPAPIKeyStatus();
        } catch (error) {
            this._showApiError(error);
        }
    }

    // --- Remote Access / Tunnel ---

    async loadTunnelStatus() {
        try {
            const data = await this.api('GET', '/tunnel/status');
            this._tunnelStatus = data;
            this.updateTunnelUI(data);
        } catch (e) { /* ignore */ }
    }

    updateTunnelUI(data) {
        const dot = document.getElementById('tunnel-status-dot');
        const text = document.getElementById('tunnel-status-text');
        const urlDisplay = document.getElementById('tunnel-url-display');
        const usageDisplay = document.getElementById('tunnel-usage-display');
        const toggleBtn = document.getElementById('tunnel-toggle-btn');
        const pairingSection = document.getElementById('tunnel-pairing-section');
        const devicesSection = document.getElementById('tunnel-devices-section');

        if (!dot || !text) return;

        const colors = { connected: '#3fb950', connecting: '#d29922', disconnected: '#484f58', disabled: '#484f58' };
        const labels = { connected: 'Connected', connecting: 'Connecting...', disconnected: 'Disconnected', disabled: 'Disabled' };

        dot.style.background = colors[data.status] || colors.disabled;
        text.textContent = labels[data.status] || data.status;

        if (data.url && data.status === 'connected') {
            if (urlDisplay) {
                urlDisplay.style.display = 'block';
                urlDisplay.textContent = data.url;
            }
            if (pairingSection) pairingSection.style.display = 'block';
        } else {
            if (urlDisplay) urlDisplay.style.display = 'none';
            if (pairingSection) pairingSection.style.display = 'none';
        }

        // Usage display
        if (usageDisplay && data.usage) {
            const u = data.usage;
            const bytesUsedMB = (u.bytes_used / (1024 * 1024)).toFixed(1);
            const bytesLimitMB = (u.bytes_limit / (1024 * 1024)).toFixed(0);
            usageDisplay.style.display = 'block';
            usageDisplay.textContent = `Requests: ${u.requests_used} / ${u.requests_limit} this hour | Data: ${bytesUsedMB} MB / ${bytesLimitMB} MB`;
        } else if (usageDisplay) {
            usageDisplay.style.display = 'none';
        }

        if (toggleBtn) {
            if (data.status === 'connected' || data.status === 'connecting') {
                toggleBtn.textContent = 'Disable';
                toggleBtn.className = 'btn btn-danger btn-sm';
            } else {
                toggleBtn.textContent = 'Enable';
                toggleBtn.className = 'btn btn-primary btn-sm';
            }
        }

        if (devicesSection && data.device_count > 0) {
            devicesSection.style.display = 'block';
            this.loadTunnelDevices();
        }

        // Show relay URL
        const relayDisplay = document.getElementById('tunnel-relay-url-display');
        if (relayDisplay && data.relay_url) {
            relayDisplay.textContent = data.relay_url;
        } else if (relayDisplay) {
            relayDisplay.textContent = '(not configured)';
        }
    }


    async toggleTunnel() {
        try {
            const status = this._tunnelStatus?.status;
            if (status === 'connected' || status === 'connecting') {
                await this.api('POST', '/tunnel/disable');
                this.showToast('Success', 'Remote access disabled', 'success');
            } else {
                await this.api('POST', '/tunnel/enable');
                this.showToast('Success', 'Connecting to relay...', 'success');
            }
            setTimeout(() => this.loadTunnelStatus(), 1000);
        } catch (error) {
            this._showApiError(error);
        }
    }

    showPairForm() {
        const form = document.getElementById('tunnel-pair-form');
        const startBtn = document.getElementById('pair-start-btn');
        if (!form) return;

        // Populate pairing link
        const pairUrlEl = document.getElementById('tunnel-pair-url');
        if (pairUrlEl && this._tunnelStatus?.url) {
            pairUrlEl.textContent = this._tunnelStatus.url + '/pair';
        }

        // Build digit inputs dynamically
        const container = document.getElementById('pair-code-inputs');
        container.innerHTML = '';
        const inputStyle = 'width: 40px; height: 48px; text-align: center; font-size: 22px; font-weight: bold; font-family: monospace; background: var(--color-bg-tertiary); border: 2px solid var(--color-border); border-radius: 8px; color: var(--color-text);';
        for (let d = 0; d < 6; d++) {
            const inp = document.createElement('input');
            inp.type = 'text';
            inp.maxLength = 1;
            inp.inputMode = 'numeric';
            inp.pattern = '[0-9]';
            inp.autocomplete = 'off';
            inp.className = 'pair-digit-input';
            inp.style.cssText = inputStyle;
            container.appendChild(inp);
        }

        const inputs = container.querySelectorAll('.pair-digit-input');
        const btn = document.getElementById('pair-confirm-btn');

        const checkComplete = () => {
            const code = Array.from(inputs).map(i => i.value).join('');
            if (btn) btn.disabled = code.length < 6;
        };

        inputs.forEach((input, i) => {
            input.addEventListener('input', (e) => {
                const val = e.target.value.replace(/[^0-9]/g, '');
                e.target.value = val;
                if (val && i < inputs.length - 1) inputs[i + 1].focus();
                checkComplete();
            });
            input.addEventListener('keydown', (e) => {
                if (e.key === 'Backspace' && !e.target.value && i > 0) {
                    inputs[i - 1].focus();
                }
            });
            input.addEventListener('paste', (e) => {
                e.preventDefault();
                const text = (e.clipboardData || window.clipboardData).getData('text').replace(/[^0-9]/g, '');
                for (let j = 0; j < Math.min(text.length, inputs.length); j++) {
                    inputs[j].value = text[j];
                }
                if (text.length >= inputs.length) inputs[inputs.length - 1].focus();
                checkComplete();
            });
        });

        // Show form, hide button, focus first input
        form.style.display = 'block';
        if (startBtn) startBtn.style.display = 'none';
        inputs[0]?.focus();
    }

    async confirmPairing() {
        const container = document.getElementById('pair-code-inputs');
        if (!container) return;

        const inputs = container.querySelectorAll('.pair-digit-input');
        const code = Array.from(inputs).map(i => i.value).join('');
        if (code.length < 6) return;

        const btn = document.getElementById('pair-confirm-btn');
        if (btn) { btn.disabled = true; btn.textContent = 'Pairing...'; }

        try {
            await this.api('POST', '/tunnel/pair-confirm', { code });
            this.showToast('Success', 'Device paired successfully', 'success');
            // Reset back to button state
            const form = document.getElementById('tunnel-pair-form');
            const startBtn = document.getElementById('pair-start-btn');
            if (form) form.style.display = 'none';
            if (startBtn) startBtn.style.display = '';
            this.loadTunnelDevices();
            this.loadTunnelStatus();
        } catch (error) {
            this.showToast('Error', error.message || 'Invalid or expired code', 'error');
            if (btn) { btn.disabled = false; btn.textContent = 'Confirm Pairing'; }
        }
    }

    async loadTunnelDevices() {
        try {
            const devices = await this.api('GET', '/tunnel/devices');
            const list = document.getElementById('tunnel-devices-list');
            if (!list) return;

            if (!devices || devices.length === 0) {
                list.innerHTML = '<div style="font-size: 12px; color: var(--text-secondary, #999);">No paired devices</div>';
                return;
            }

            list.innerHTML = devices.map(d => {
                const lastSeen = new Date(d.last_seen_at).toLocaleString();
                const statusColor = d.revoked ? '#f85149' : '#3fb950';
                const statusText = d.revoked ? 'Revoked' : 'Active';
                return `
                    <div style="display: flex; align-items: center; justify-content: space-between; padding: 6px 0; border-bottom: 1px solid var(--border-color, #21262d); font-size: 12px;">
                        <div>
                            <div style="font-weight: 500;">${this.escapeHtml(d.device_name)}</div>
                            <div style="color: var(--text-secondary, #999);">Last seen: ${lastSeen}</div>
                        </div>
                        <div style="display: flex; align-items: center; gap: 8px;">
                            <span style="color: ${statusColor}; font-size: 11px;">${statusText}</span>
                            ${d.revoked ? `<button class="btn btn-danger-outline btn-xs" onclick="app.deletePairedDevice('${d.id}')" title="Delete permanently">Delete</button>`
                                        : `<button class="btn btn-danger-outline btn-xs" onclick="app.revokePairedDevice('${d.id}')" title="Revoke access">Revoke</button>`}
                        </div>
                    </div>
                `;
            }).join('');

            const devicesSection = document.getElementById('tunnel-devices-section');
            if (devicesSection) devicesSection.style.display = 'block';
        } catch (e) { /* ignore */ }
    }

    async revokePairedDevice(id) {
        try {
            await this.api('DELETE', `/tunnel/devices/${id}`);
            this.showToast('Success', 'Device revoked', 'success');
            this.loadTunnelDevices();
            this.loadTunnelStatus();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async deletePairedDevice(id) {
        try {
            await this.api('DELETE', `/tunnel/devices/${id}/permanent`);
            this.showToast('Success', 'Device deleted', 'success');
            this.loadTunnelDevices();
            this.loadTunnelStatus();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async connectDeciQueue() {
        const input = document.getElementById('deciqueue-link');
        const btn = document.getElementById('deciqueue-connect-btn');
        const box = document.getElementById('deciqueue-connect-result');
        const link = input ? input.value.trim() : '';
        if (!link) return;
        if (btn) btn.disabled = true;
        try {
            await this.api('POST', '/deciqueue/connections', { link });
            if (box) {
                box.textContent = 'Connected. Accept the connection in the app; the cards arrive in a few seconds.';
                box.style.display = 'block';
            }
            if (input) input.value = '';
            this.loadDeciQueueConnections();
        } catch (error) {
            this._showApiError(error);
        } finally {
            if (btn) btn.disabled = false;
        }
    }

    async loadDeciQueueConnections() {
        const list = document.getElementById('deciqueue-connections-list');
        if (!list) return;
        const muted = 'font-size: 12px; color: var(--text-secondary, #999);';
        try {
            const result = await this.api('GET', '/deciqueue/connections');
            const connections = ((result && result.connections) || []).filter(c => c.status !== 'ended');
            if (connections.length === 0) {
                list.innerHTML = `<div style="${muted}">No connected apps</div>`;
                return;
            }
            list.innerHTML = connections.map(c => {
                let host = c.relay;
                try { host = new URL(c.relay).host; } catch (e) { /* keep as is */ }
                const contact = c.last_contact_at ? new Date(c.last_contact_at).toLocaleString() : 'not yet';
                const problem = c.last_error ? `<div style="color: #f85149;">${this.escapeHtml(c.last_error)}</div>` : '';
                return `
                    <div style="display: flex; align-items: center; justify-content: space-between; gap: 8px; padding: 6px 0; border-bottom: 1px solid var(--border-color, #21262d); font-size: 12px;">
                        <div style="min-width: 0;">
                            <div style="font-weight: 500;">App via ${this.escapeHtml(host)}</div>
                            <div style="color: var(--text-secondary, #999);">Connected ${this.escapeHtml(new Date(c.created_at).toLocaleString())} · last contact: ${this.escapeHtml(contact)}</div>
                            ${problem}
                        </div>
                        <button class="btn btn-danger-outline btn-xs" onclick="app.disconnectDeciQueue('${this._escapeAttr(c.id)}')" title="Disconnect this app">Disconnect</button>
                    </div>`;
            }).join('');
        } catch (e) {
            list.innerHTML = `<div style="${muted}">Could not load connected apps</div>`;
        }
    }

    async loadDecisionAgentNames() {
        const list = document.getElementById('decision-agent-names-list');
        if (!list) return;
        const muted = 'font-size: 12px; color: var(--text-secondary, #999);';
        try {
            const result = await this.api('GET', '/decisions/agent-names');
            const names = (result && result.names) || [];
            if (names.length === 0) {
                list.innerHTML = `<div style="${muted}">No agent has asked yet</div>`;
                return;
            }
            list.innerHTML = names.map((n, i) => `
                <form onsubmit="event.preventDefault(); app.saveDecisionAgentName(${i});" style="display: flex; align-items: center; gap: 6px; padding: 4px 0; font-size: 12px;">
                    <code style="flex: 0 0 auto; min-width: 70px;">${this.escapeHtml(n.slug)}</code>
                    <input id="agent-name-${i}" value="${this.escapeHtml(n.display_name)}" maxlength="60" aria-label="Name shown for ${this.escapeHtml(n.slug)}" data-owner="${this.escapeHtml(n.owner_id)}" data-slug="${this.escapeHtml(n.slug)}" style="flex: 1; min-width: 0; padding: 6px 8px; background: var(--color-bg-tertiary); border: 1px solid var(--color-border); border-radius: 6px; color: inherit;">
                    <button class="btn btn-xs" type="submit" title="Save the name shown for this agent">Save</button>
                </form>`).join('');
        } catch (e) {
            list.innerHTML = `<div style="${muted}">Could not load agent names</div>`;
        }
    }

    async saveDecisionAgentName(i) {
        const input = document.getElementById(`agent-name-${i}`);
        if (!input || !input.value.trim()) return;
        try {
            await this.api('PUT', '/decisions/agent-names', { owner_id: input.dataset.owner, slug: input.dataset.slug, display_name: input.value.trim() });
            this.showToast('Success', 'Name saved', 'success');
            this.loadDecisionAgentNames();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async disconnectDeciQueue(id) {
        try {
            await this.api('DELETE', `/deciqueue/connections/${encodeURIComponent(id)}`);
            this.showToast('Success', 'App disconnected', 'success');
            this.loadDeciQueueConnections();
        } catch (error) {
            this._showApiError(error);
        }
    }

    async loadToolPolicies() {
        const container = document.getElementById('tp-contexts');
        if (!container) return;

        try {
            const contexts = [
                { key: 'session', label: 'Session (Claude Code sessions)' },
                { key: 'chat', label: 'Chat (AI Assistant)' },
                { key: 'http', label: 'HTTP (External MCP)' },
            ];

            // Fetch tools per context and policies in parallel
            const [mcpTools, chatTools, policies] = await Promise.all([
                this.api('GET', '/config/mcp-tools'),
                this.api('GET', '/config/mcp-tools?context=chat'),
                this.api('GET', '/config/tool-policies'),
            ]);

            this._tpTools = mcpTools; // for project modal (uses MCP tools)
            const toolsByContext = { session: mcpTools, chat: chatTools, http: mcpTools };

            container.innerHTML = contexts.map(ctx => {
                // Sessions default to deny_all (no tools), chat/http default to allow_all
                const defaultMode = ctx.key === 'session' ? 'deny_all' : 'allow_all';
                let policy = { mode: defaultMode, denied: [], allowed: [] };
                try { if (policies[ctx.key]) policy = JSON.parse(policies[ctx.key]); } catch(e) {}
                const denied = new Set(policy.denied || []);
                const allowed = new Set(policy.allowed || []);
                const mode = policy.mode || 'allow_all';
                const tools = toolsByContext[ctx.key];

                const toolCheckboxes = tools.map(t => {
                    let checked;
                    if (mode === 'deny_all') {
                        checked = allowed.has(t.name);
                    } else {
                        checked = !denied.has(t.name);
                    }
                    const shortDesc = t.description.length > 60 ? t.description.slice(0, 60) + '...' : t.description;
                    return `<label class="tp-tool-item" title="${this.escapeHtml(t.description)}">
                        <input type="checkbox" data-ctx="${ctx.key}" data-tool="${this.escapeHtml(t.name)}" ${checked ? 'checked' : ''}>
                        <span class="tp-tool-name">${this.escapeHtml(t.name)}</span>
                        <span class="tp-tool-desc">${this.escapeHtml(shortDesc)}</span>
                    </label>`;
                }).join('');

                return `<div class="tp-context-section">
                    <div class="tp-context-header" onclick="app.toggleTPContext('${ctx.key}')">
                        <span class="tp-context-arrow" id="tp-arrow-${ctx.key}">&#9654;</span>
                        <strong>${ctx.label}</strong>
                        <span class="tp-context-summary" id="tp-summary-${ctx.key}"></span>
                    </div>
                    <div class="tp-context-body" id="tp-body-${ctx.key}" style="display:none;">
                        <div style="display: flex; gap: 8px; margin-bottom: 8px; align-items: center;">
                            <button class="btn btn-sm btn-secondary" onclick="app.tpSelectAll('${ctx.key}', true)">Select All</button>
                            <button class="btn btn-sm btn-secondary" onclick="app.tpSelectAll('${ctx.key}', false)">Deselect All</button>
                        </div>
                        <div class="tp-tool-grid">${toolCheckboxes}</div>
                    </div>
                </div>`;
            }).join('');

            // Update summaries
            for (const ctx of contexts) {
                this._updateTPSummary(ctx.key);
            }

            // Listen for checkbox changes to update summary
            container.addEventListener('change', (e) => {
                if (e.target.dataset.ctx) this._updateTPSummary(e.target.dataset.ctx);
            });
        } catch (e) {
            container.innerHTML = '<span style="color: var(--color-text-muted); font-size: 12px;">Failed to load tool policies</span>';
        }
    }

    _updateTPSummary(ctx) {
        const all = document.querySelectorAll(`input[data-ctx="${ctx}"]`);
        const checked = document.querySelectorAll(`input[data-ctx="${ctx}"]:checked`);
        const el = document.getElementById(`tp-summary-${ctx}`);
        if (el) {
            if (checked.length === all.length) {
                el.textContent = 'All tools enabled';
                el.style.color = 'var(--color-success)';
            } else if (checked.length === 0) {
                el.textContent = 'All tools disabled';
                el.style.color = 'var(--color-danger, #e74c3c)';
            } else {
                el.textContent = `${checked.length}/${all.length} tools enabled`;
                el.style.color = 'var(--color-warning, #f39c12)';
            }
        }
    }

    toggleTPContext(ctx) {
        const body = document.getElementById(`tp-body-${ctx}`);
        const arrow = document.getElementById(`tp-arrow-${ctx}`);
        if (!body) return;
        const open = body.style.display !== 'none';
        body.style.display = open ? 'none' : '';
        if (arrow) arrow.innerHTML = open ? '&#9654;' : '&#9660;';
    }

    tpSelectAll(ctx, checked) {
        document.querySelectorAll(`input[data-ctx="${ctx}"]`).forEach(cb => cb.checked = checked);
        this._updateTPSummary(ctx);
    }

    async saveToolPolicies() {
        const policies = {};
        for (const ctx of ['session', 'chat', 'http']) {
            const all = document.querySelectorAll(`input[data-ctx="${ctx}"]`);
            const checked = document.querySelectorAll(`input[data-ctx="${ctx}"]:checked`);

            if (checked.length === all.length) {
                policies[ctx] = JSON.stringify({ mode: 'allow_all' });
            } else if (checked.length === 0) {
                policies[ctx] = JSON.stringify({ mode: 'deny_all' });
            } else {
                // Use the smaller list for efficiency
                if (checked.length <= all.length / 2) {
                    // More denied than allowed -> deny_all + allowed list
                    const allowed = Array.from(checked).map(cb => cb.dataset.tool);
                    policies[ctx] = JSON.stringify({ mode: 'deny_all', allowed });
                } else {
                    // More allowed than denied -> allow_all + denied list
                    const unchecked = document.querySelectorAll(`input[data-ctx="${ctx}"]:not(:checked)`);
                    const denied = Array.from(unchecked).map(cb => cb.dataset.tool);
                    policies[ctx] = JSON.stringify({ mode: 'allow_all', denied });
                }
            }
        }
        try {
            await this.api('PUT', '/config/tool-policies', policies);
            this.showToast('Success', 'Tool policies saved', 'success');
        } catch (error) {
            this._showApiError(error);
        }
    }

    showAISkillCreator() {
        const modalContent = `
            <div class="form-group">
                <label class="form-label">Describe the skill you want to create</label>
                <textarea id="ai-skill-description" class="form-textarea" rows="4"
                    placeholder="e.g., A skill that enforces Python best practices, including type hints, docstrings, and PEP 8 compliance..."></textarea>
            </div>
            <div id="ai-skill-progress" class="hidden" style="margin-top: 12px;">
                <div style="display: flex; align-items: center; gap: 8px; margin-bottom: 8px;">
                    <div class="spinner-small" style="width: 16px; height: 16px; border: 2px solid var(--color-border); border-top-color: var(--color-primary); border-radius: 50%; animation: spin 0.8s linear infinite;"></div>
                    <span style="font-size: 13px; color: var(--color-text-secondary);">Generating skill...</span>
                </div>
                <div id="ai-skill-preview" style="background: var(--color-bg); border-radius: 8px; padding: 12px; font-size: 12px; max-height: 300px; overflow-y: auto; white-space: pre-wrap; font-family: monospace;"></div>
            </div>
        `;

        this.showModal('Create Skill with AI', modalContent, `
            <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
            <button id="ai-skill-generate-btn" class="btn btn-primary" onclick="app.generateAISkill()">Generate</button>
            <button id="ai-skill-save-btn" class="btn btn-success hidden" onclick="app.saveAIGeneratedSkill()">Save Skill</button>
        `);
    }

    async generateAISkill() {
        const description = document.getElementById('ai-skill-description')?.value?.trim();
        if (!description) {
            this.showToast('Error', 'Please enter a description', 'error');
            return;
        }

        const progressEl = document.getElementById('ai-skill-progress');
        const previewEl = document.getElementById('ai-skill-preview');
        const genBtn = document.getElementById('ai-skill-generate-btn');
        const saveBtn = document.getElementById('ai-skill-save-btn');

        if (progressEl) progressEl.classList.remove('hidden');
        if (genBtn) genBtn.disabled = true;
        if (previewEl) previewEl.textContent = '';

        let fullText = '';

        try {
            const resp = await fetch('/api/ai/generate-skill', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ description }),
            });

            if (!resp.ok) {
                let errorMsg = 'Generation failed';
                try {
                    const err = await resp.json();
                    errorMsg = err.error || errorMsg;
                } catch {
                    try { errorMsg = await resp.text(); } catch {}
                }
                throw new Error(errorMsg);
            }

            const reader = resp.body.getReader();
            const decoder = new TextDecoder();
            let buffer = '';

            while (true) {
                const { done, value } = await reader.read();
                if (done) break;

                buffer += decoder.decode(value, { stream: true });
                const lines = buffer.split('\n');
                buffer = lines.pop();

                for (const line of lines) {
                    if (!line.startsWith('data: ')) continue;
                    try {
                        const event = JSON.parse(line.slice(6));
                        if (event.type === 'text') {
                            fullText += event.data.text;
                            if (previewEl) previewEl.textContent = fullText;
                        }
                    } catch (e) { /* skip */ }
                }
            }

            // Store for save
            this._aiGeneratedSkill = fullText;
            if (saveBtn) saveBtn.classList.remove('hidden');
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        } finally {
            if (genBtn) genBtn.disabled = false;
        }
    }

    async saveAIGeneratedSkill() {
        if (!this._aiGeneratedSkill) return;

        try {
            // Try to parse as JSON (the model should return a JSON object)
            let skillData;
            try {
                skillData = JSON.parse(this._aiGeneratedSkill);
            } catch (e) {
                // If not JSON, use raw text as content
                skillData = {
                    name: 'AI Generated Skill',
                    content: this._aiGeneratedSkill,
                    category: 'ai-generated',
                };
            }

            await this.api('POST', '/config/skills', {
                name: skillData.name || 'AI Generated Skill',
                content: skillData.content || this._aiGeneratedSkill,
                enabled: true,
                category: skillData.category || 'ai-generated',
            });

            this.showToast('Success', `Skill "${skillData.name}" created`, 'success');
            this.hideModal();
            this.loadConfig();
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }
    // ============ Project Tasks ============

    async loadProjectTasks(projectId) {
        const container = document.getElementById('project-tasks-list');
        const summaryEl = document.getElementById('project-tasks-summary');
        if (!container) return;

        try {
            const [tasks, sessionSummaryRaw] = await Promise.all([
                this.api('GET', `/projects/${projectId}/tasks`),
                this.api('GET', `/projects/${projectId}/tasks/session-summary`).catch(() => [])
            ]);
            this._pruneVisibleTaskApprovalSelection(tasks);
            // Build lookup: taskID -> {session_count, active_count, latest_session}
            this._taskSessionSummary = {};
            (sessionSummaryRaw || []).forEach(s => { this._taskSessionSummary[s.task_id] = s; });

            // Build summary (exclude umbrella tasks — only count leaf tasks)
            if (summaryEl) {
                const parentIds = new Set();
                tasks.filter(t => t.parent_id?.Valid).forEach(t => parentIds.add(t.parent_id.Int64));
                const counts = { todo: 0, in_progress: 0, awaiting_approval: 0, done: 0 };
                tasks.filter(t => !parentIds.has(t.id)).forEach(t => { if (counts[t.status] !== undefined) counts[t.status]++; });
                summaryEl.innerHTML = `
                    <span class="summary-item"><span class="badge-todo task-status-badge" style="cursor:default">${counts.todo}</span> todo</span>
                    <span class="summary-item"><span class="badge-in_progress task-status-badge" style="cursor:default">${counts.in_progress}</span> prog</span>
                    ${counts.awaiting_approval > 0 ? `<span class="summary-item"><span class="badge-awaiting_approval task-status-badge" style="cursor:default">${counts.awaiting_approval}</span> approval</span>` : ''}
                    <span class="summary-item"><span class="badge-done task-status-badge" style="cursor:default">${counts.done}</span> done</span>
                `;
            }

            if (tasks.length === 0) {
                container.innerHTML = '<div class="task-empty">No tasks yet. Click "+ Add Task" to create one.</div>';
                return;
            }

            // Group by parent
            const topLevel = tasks.filter(t => !t.parent_id?.Valid);
            const children = {};
            tasks.filter(t => t.parent_id?.Valid).forEach(t => {
                const pid = t.parent_id.Int64;
                if (!children[pid]) children[pid] = [];
                children[pid].push(t);
            });

            // Separate active and done top-level tasks
            const activeTasks = topLevel.filter(t => t.status !== 'done');
            const doneTasks = topLevel.filter(t => t.status === 'done');
            // Sort done tasks by most recent updated_at (considering subtasks)
            doneTasks.sort((a, b) => {
                const aKids = children[a.id] || [];
                const bKids = children[b.id] || [];
                const aMax = Math.max(new Date(a.updated_at), ...aKids.map(k => new Date(k.updated_at)));
                const bMax = Math.max(new Date(b.updated_at), ...bKids.map(k => new Date(k.updated_at)));
                return bMax - aMax;
            });

            let html = '';
            for (const task of activeTasks) {
                const kids = children[task.id] || [];
                const hasChildren = kids.length > 0;
                html += this.renderTaskCard(task, projectId, hasChildren, 0, 0, kids);
                if (hasChildren) {
                    const collapsed = this._collapsedTasks?.has(task.id) ? ' collapsed' : '';
                    html += `<div class="task-subtasks${collapsed}" data-parent-id="${task.id}">`;
                    let subOrder = 1;
                    for (const sub of children[task.id]) {
                        const subIdx = sub.status === 'done' ? 0 : subOrder++;
                        html += this.renderTaskCard(sub, projectId, false, subIdx, task.sort_order);
                    }
                    html += `<button class="btn-add-task" onclick="app.showTaskModal(${projectId}, null, ${task.id})" style="margin-top:4px;padding:4px 8px;font-size:11px;">+ Subtask</button>`;
                    html += '</div>';
                }
            }

            // Done section at the bottom
            if (doneTasks.length > 0) {
                const doneCollapsed = this._doneCollapsed ? ' collapsed' : '';
                html += `
                    <div class="done-section">
                        <div class="done-section-header" onclick="app.toggleDoneSection()">
                            <svg class="done-section-chevron${this._doneCollapsed ? ' collapsed' : ''}" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="6 9 12 15 18 9"/></svg>
                            <span class="done-section-title">Completed</span>
                            <span class="done-section-count">${doneTasks.length}</span>
                        </div>
                        <div class="done-section-body${doneCollapsed}">`;
                for (const task of doneTasks) {
                    const kids = children[task.id] || [];
                    const hasChildren = kids.length > 0;
                    html += this.renderTaskCard(task, projectId, hasChildren, 0, 0, kids);
                    if (hasChildren) {
                        const collapsed = this._collapsedTasks?.has(task.id) ? ' collapsed' : '';
                        html += `<div class="task-subtasks${collapsed}" data-parent-id="${task.id}">`;
                        let subOrder = 1;
                        for (const sub of children[task.id]) {
                            html += this.renderTaskCard(sub, projectId, false, subOrder++);
                        }
                        html += '</div>';
                    }
                }
                html += `
                        </div>
                    </div>`;
            }

            container.innerHTML = this._buildTaskBulkToolbar('project', tasks, projectId) + html;
            this.setupTaskDragAndDrop(projectId);
        } catch (e) {
            container.innerHTML = '<div class="task-empty">Failed to load tasks.</div>';
        }
    }

    renderTaskCard(task, projectId, hasChildren = false, subIndex = 0, parentOrder = 0, childrenList = [], approvalScope = 'project') {
        const now = new Date();
        const isOverdue = task.due_date?.Valid && new Date(task.due_date.Time) < now && task.status !== 'done';
        const isDone = task.status === 'done';
        const isSubtask = task.parent_id?.Valid;

        const priorityClass = `priority-${task.priority}`;
        const overdueClass = isOverdue ? ' task-overdue' : '';
        const doneClass = isDone ? ' task-done' : '';

        let dueDateHtml = '';
        if (task.due_date?.Valid) {
            const d = new Date(task.due_date.Time);
            const dateStr = d.toLocaleDateString('en-US', { day: '2-digit', month: '2-digit' });
            const timeStr = d.toLocaleTimeString('en-US', { hour: '2-digit', minute: '2-digit' });
            const overdueTag = isOverdue ? ' overdue' : '';
            dueDateHtml = `<span class="task-due${overdueTag}">
                <svg width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="10"/><path d="M12 6v6l4 2"/></svg>
                ${dateStr} ${timeStr}
            </span>`;
        }

        const descPreview = task.description ? `<span class="task-description-preview">${this.escapeHtml(task.description.substring(0, 80))}</span>` : '';

        // Session indicator
        const sessSummary = this._taskSessionSummary?.[task.id];
        let sessionIndicatorHtml = '';
        if (sessSummary?.active_count > 0) {
            sessionIndicatorHtml = `<span class="task-session-indicator active" title="${sessSummary.active_count} active session(s)">
                <svg width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="4 17 10 11 4 5"/><line x1="12" y1="19" x2="20" y2="19"/></svg>
            </span>`;
        } else if (sessSummary?.session_count > 0) {
            sessionIndicatorHtml = `<span class="task-session-indicator past" title="${sessSummary.session_count} past session(s)">
                <svg width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="10"/><path d="M12 6v6l4 2"/></svg>
            </span>`;
        }

        // Start session button (only for non-done tasks)
        const startSessionBtn = !isDone ? `
            <button class="btn-icon btn-start-session" onclick="event.stopPropagation();app.startSessionFromTask(${projectId}, ${task.id})" title="Start Session">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polygon points="5 3 19 12 5 21 5 3"/></svg>
            </button>` : '';

        // Order number badge (done tasks and subtasks never show order number)
        const hasSubIndex = subIndex > 0 && parentOrder > 0;
        const orderNum = (!isDone && !hasSubIndex && task.sort_order > 0) ? `<span class="task-order-num">${task.sort_order}</span>` : '';
        const subIndexLabel = hasSubIndex ? `<span class="task-sub-index">${parentOrder}.${subIndex}</span>` : '';

        // Collapse button for parent tasks with children
        const collapseBtn = hasChildren ? `
            <button class="btn-icon task-collapse-btn${this._collapsedTasks?.has(task.id) ? ' collapsed' : ''}" onclick="event.stopPropagation();app.toggleTaskCollapse(${task.id})" title="Collapse/Expand">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="6 9 12 15 18 9"/></svg>
            </button>` : '';

        // Umbrella task badge and progress
        let umbrellaHtml = '';
        if (hasChildren && childrenList.length > 0) {
            const total = childrenList.length;
            const done = childrenList.filter(c => c.status === 'done').length;
            const inProg = childrenList.filter(c => c.status === 'in_progress').length;
            const pct = Math.round((done / total) * 100);
            umbrellaHtml = `<span class="task-umbrella-badge" title="${done}/${total} completed, ${inProg} in progress">${done}/${total}</span>
                <span class="task-umbrella-progress"><span class="task-umbrella-progress-bar" style="width:${pct}%"></span></span>`;
        }

        // Drag handle (desktop) - hidden for done tasks
        const dragHandle = isDone ? '' : `
            <div class="task-drag-handle" title="Drag to reorder">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                    <circle cx="8" cy="6" r="1.5"/><circle cx="16" cy="6" r="1.5"/>
                    <circle cx="8" cy="12" r="1.5"/><circle cx="16" cy="12" r="1.5"/>
                    <circle cx="8" cy="18" r="1.5"/><circle cx="16" cy="18" r="1.5"/>
                </svg>
            </div>`;

        const umbrellaClass = hasChildren ? ' task-umbrella' : '';
        const approvalCheckbox = task.status === 'awaiting_approval' ? `
            <label class="task-bulk-checkbox-wrap" title="Select task for bulk approval" onclick="event.stopPropagation()">
                <input class="task-bulk-checkbox" type="checkbox" data-scope="${approvalScope}" data-task-id="${task.id}"
                    ${this._selectedTaskApprovals?.has(task.id) ? 'checked' : ''}
                    onchange="app.toggleTaskApprovalSelection('${approvalScope}', ${task.id}, this.checked)">
            </label>` : '';

        return `
            <div class="task-card${overdueClass}${doneClass}${umbrellaClass}" data-task-id="${task.id}" data-sort-order="${task.sort_order || 0}" data-project-id="${projectId}">
                ${dragHandle}
                ${approvalCheckbox}
                <div class="task-priority-indicator ${priorityClass}"></div>
                <div class="task-card-body">
                    <div class="task-card-top">
                        ${subIndexLabel}
                        ${orderNum}
                        ${collapseBtn}
                        <span class="task-title" onclick="app.viewTaskDetail(${projectId}, ${task.id})" style="cursor:pointer;">${this.escapeHtml(task.title)}</span>
                        ${umbrellaHtml}
                        ${sessionIndicatorHtml}
                        <span class="task-status-badge badge-${task.status}" onclick="app.cycleTaskStatus(${projectId}, ${task.id}, '${task.status}')">${task.status.replace('_', ' ')}</span>
                    </div>
                    <div class="task-card-meta">
                        ${dueDateHtml}
                        ${descPreview}
                    </div>
                </div>
                <div class="task-card-actions">
                    ${startSessionBtn}
                    <button class="btn-icon" onclick="app.showTaskModal(${projectId}, ${task.id})" title="Edit">
                        <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M11 4H4a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-7"/><path d="M18.5 2.5a2.121 2.121 0 0 1 3 3L12 15l-4 1 1-4 9.5-9.5z"/></svg>
                    </button>
                    <button class="btn-icon" onclick="app.duplicateTask(${projectId}, ${task.id})" title="Duplicate">
                        <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="9" y="9" width="13" height="13" rx="2" ry="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg>
                    </button>
                    <button class="btn-icon" onclick="app.deleteTask(${projectId}, ${task.id})" title="Delete">
                        <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="3 6 5 6 21 6"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/></svg>
                    </button>
                </div>
            </div>
        `;
    }

    // Move a task up or down by swapping with its sibling, then persist via API.
    async moveTask(projectId, taskId, direction) {
        // Find the card in any visible container (project or global view)
        const card = document.querySelector(`.task-card[data-task-id="${taskId}"]`);
        if (!card) return;

        const parent = card.parentElement;
        const siblings = Array.from(parent.querySelectorAll(':scope > .task-card'));
        const idx = siblings.indexOf(card);

        let swapCard = null;
        if (direction === 'up' && idx > 0) {
            swapCard = siblings[idx - 1];
            // Move card (and its subtask container) before swap target
            const subtasks = parent.querySelector(`.task-subtasks[data-parent-id="${taskId}"]`);
            const swapSubtasks = parent.querySelector(`.task-subtasks[data-parent-id="${swapCard.dataset.taskId}"]`);
            parent.insertBefore(card, swapCard);
            if (subtasks) parent.insertBefore(subtasks, swapCard);
        } else if (direction === 'down' && idx < siblings.length - 1) {
            swapCard = siblings[idx + 1];
            const subtasks = parent.querySelector(`.task-subtasks[data-parent-id="${taskId}"]`);
            const swapSubtasks = parent.querySelector(`.task-subtasks[data-parent-id="${swapCard.dataset.taskId}"]`);
            // Insert after swap target (skip its subtask container)
            let insertRef = swapCard.nextSibling;
            if (insertRef?.classList?.contains('task-subtasks') && insertRef.dataset.parentId === swapCard.dataset.taskId) {
                insertRef = insertRef.nextSibling;
            }
            parent.insertBefore(card, insertRef);
            if (subtasks) parent.insertBefore(subtasks, card.nextSibling);
        }

        if (!swapCard) return;

        // Determine which container holds these tasks and save accordingly
        const projectContainer = document.getElementById('project-tasks-list');
        const globalContainer = document.getElementById('all-tasks-list');

        if (projectContainer && projectContainer.contains(card)) {
            this.saveTaskReorder(projectId);
        } else if (globalContainer && globalContainer.contains(card)) {
            this._saveAllTasksReorder(globalContainer);
        } else {
            // Fallback: direct API swap
            this.saveTaskReorder(projectId);
        }
    }

    async cycleTaskStatus(projectId, taskId, currentStatus) {
        // awaiting_approval should open detail view for approve/reject, not cycle
        if (currentStatus === 'awaiting_approval') {
            this.viewTaskDetail(projectId, taskId);
            return;
        }
        const cycle = { 'todo': 'in_progress', 'in_progress': 'awaiting_approval', 'done': 'todo' };
        const newStatus = cycle[currentStatus] || 'todo';
        try {
            await this.api('PATCH', `/projects/${projectId}/tasks/${taskId}/status`, { status: newStatus });
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async deleteTask(projectId, taskId, { onConfirm } = {}) {
        // Fetch project tasks to count subtasks
        let subtaskCount = 0;
        try {
            const tasks = await this.api('GET', `/projects/${projectId}/tasks`);
            subtaskCount = tasks.filter(t => t.parent_id?.Valid && t.parent_id.Int64 === taskId).length;
        } catch (e) { /* proceed without count */ }

        let message = 'The task will be permanently removed.';
        let confirmLabel = 'Delete';
        if (subtaskCount > 0) {
            message = `The task and its <strong>${subtaskCount} subtask(s)</strong> will be permanently removed.`;
            confirmLabel = 'Delete all';
        }

        showConfirmModal(
            'Delete task?',
            message,
            async () => {
                try {
                    if (onConfirm) onConfirm();
                    await this.api('DELETE', `/projects/${projectId}/tasks/${taskId}`);
                    this.showToast('Success', 'Task deleted', 'success');
                } catch (e) {
                    this.showToast('Error', e.message, 'error');
                }
            },
            confirmLabel
        );
    }

    async duplicateTask(projectId, taskId) {
        try {
            await this.api('POST', `/projects/${projectId}/tasks/${taskId}/duplicate`);
            this.showToast('Success', 'Task duplicated', 'success');
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    _getTaskApprovalSelection() {
        if (!(this._selectedTaskApprovals instanceof Set)) {
            this._selectedTaskApprovals = new Set();
        }
        return this._selectedTaskApprovals;
    }

    _pruneVisibleTaskApprovalSelection(tasks) {
        const selection = this._getTaskApprovalSelection();
        for (const task of tasks || []) {
            if (task.status !== 'awaiting_approval') selection.delete(task.id);
        }
    }

    _buildTaskBulkToolbar(scope, tasks, projectId = null, pendingAvailable = null) {
        const pending = (tasks || []).filter(task => task.status === 'awaiting_approval');
        const selection = this._getTaskApprovalSelection();
        const selectedCount = pending.filter(task => selection.has(task.id)).length;
        const hasPending = pendingAvailable === null ? pending.length > 0 : pendingAvailable;
        if (!hasPending && selectedCount === 0) return '';
        const projectArg = projectId ? projectId : 'null';
        const idPrefix = scope === 'project' ? 'project' : 'all';
        return `
            <div class="task-bulk-actions" data-bulk-scope="${scope}">
                <span class="task-bulk-selection-count"><strong id="${idPrefix}-bulk-selected-count">${selectedCount}</strong> selected</span>
                <button id="${idPrefix}-bulk-approve-selected" class="btn btn-success btn-sm" type="button"
                    onclick="app.approveSelectedTaskVerifications('${scope}', ${projectArg})" ${selectedCount === 0 ? 'disabled' : ''}>
                    Approve selected
                </button>
                <button class="btn btn-secondary btn-sm" type="button"
                    onclick="app.approveAllPendingTaskVerifications(${projectArg})">
                    Approve all pending
                </button>
            </div>`;
    }

    toggleTaskApprovalSelection(scope, taskId, checked) {
        const selection = this._getTaskApprovalSelection();
        if (checked) selection.add(taskId);
        else selection.delete(taskId);
        document.querySelectorAll(`.task-bulk-checkbox[data-task-id="${taskId}"]`).forEach(input => {
            input.checked = checked;
        });
        this._updateTaskBulkSelectionUI(scope);
    }

    _updateTaskBulkSelectionUI(scope) {
        const containerId = scope === 'project' ? 'project-tasks-list' : 'all-tasks-list';
        const idPrefix = scope === 'project' ? 'project' : 'all';
        const count = document.querySelectorAll(`#${containerId} .task-bulk-checkbox:checked`).length;
        const countEl = document.getElementById(`${idPrefix}-bulk-selected-count`);
        const button = document.getElementById(`${idPrefix}-bulk-approve-selected`);
        if (countEl) countEl.textContent = count;
        if (button) button.disabled = count === 0;
    }

    approveSelectedTaskVerifications(scope, projectId = null) {
        const containerId = scope === 'project' ? 'project-tasks-list' : 'all-tasks-list';
        const ids = Array.from(document.querySelectorAll(`#${containerId} .task-bulk-checkbox:checked`))
            .map(input => Number(input.dataset.taskId))
            .filter((id, index, values) => id > 0 && values.indexOf(id) === index);
        if (ids.length === 0) return;
        showConfirmModal(
            'Approve selected tasks?',
            `Verification of <strong>${ids.length}</strong> task(s) will be approved and they will be marked as done.`,
            () => this._executeBulkTaskApproval({ task_ids: ids, ...(projectId ? { project_id: projectId } : {}) }, projectId),
            'Approve selected'
        );
    }

    approveAllPendingTaskVerifications(projectId = null) {
        const project = projectId ? this.projects?.find(item => item.id === projectId) : null;
        const scopeLabel = project
            ? `in project <strong>${this.escapeHtml(project.name)}</strong>`
            : 'across all projects';
        showConfirmModal(
            'Approve all pending?',
            `All tasks in Awaiting Approval ${scopeLabel} will be marked as done.`,
            () => this._executeBulkTaskApproval({ all_pending: true, ...(projectId ? { project_id: projectId } : {}) }, projectId),
            'Approve all'
        );
    }

    async _executeBulkTaskApproval(payload, projectId = null) {
        try {
            const result = await this.api('POST', '/tasks/approve-bulk', payload);
            this._getTaskApprovalSelection().clear();
            const parts = [
                `${result.approved || 0} approved`,
                `${result.already_done || 0} already done`,
                `${result.failed || 0} failed`
            ];
            const failures = (result.results || []).filter(item => item.outcome === 'failed');
            if (failures.length > 0) {
                const failurePreview = failures.slice(0, 3)
                    .map(item => `#${item.task_id}: ${item.error || item.error_code || 'failed'}`)
                    .join('; ');
                parts.push(failurePreview + (failures.length > 3 ? `; +${failures.length - 3}` : ''));
            }
            this.showToast(
                result.failed ? 'Bulk approval partially completed' : 'Bulk approval completed',
                parts.join(' · '),
                result.failed ? 'warning' : 'success'
            );
            if (this.currentView === 'project-detail' && this._detailProject?.id) {
                await this.loadProjectTasks(this._detailProject.id);
            } else {
                await this.loadAllTasks();
            }
        } catch (error) {
            this.showToast('Error', error.message, 'error');
        }
    }

    // ============ Task Collapse/Expand ============

    toggleTaskCollapse(taskId) {
        if (!this._collapsedTasks) this._collapsedTasks = new Set();

        const subtaskContainer = document.querySelector(`.task-subtasks[data-parent-id="${taskId}"]`);
        const collapseBtn = subtaskContainer?.previousElementSibling?.querySelector('.task-collapse-btn');

        if (this._collapsedTasks.has(taskId)) {
            this._collapsedTasks.delete(taskId);
            subtaskContainer?.classList.remove('collapsed');
            collapseBtn?.classList.remove('collapsed');
        } else {
            this._collapsedTasks.add(taskId);
            subtaskContainer?.classList.add('collapsed');
            collapseBtn?.classList.add('collapsed');
        }
    }

    // ============ Done Section Collapse/Expand ============

    _doneCollapsed = false;

    toggleDoneSection(el) {
        if (el) {
            // Per-section toggle (grouped view) — find the section from the clicked header
            const section = el.closest('.done-section');
            if (!section) return;
            const body = section.querySelector('.done-section-body');
            const chevron = section.querySelector('.done-section-chevron');
            if (body) body.classList.toggle('collapsed');
            if (chevron) chevron.classList.toggle('collapsed');
        } else {
            // Global toggle (flat view / project scope)
            this._doneCollapsed = !this._doneCollapsed;
            const body = document.querySelector('.done-section-body');
            const chevron = document.querySelector('.done-section-chevron');
            if (body) body.classList.toggle('collapsed', this._doneCollapsed);
            if (chevron) chevron.classList.toggle('collapsed', this._doneCollapsed);
        }
    }

    // ============ Task Drag-and-Drop Reorder (SortableJS) ============

    _sortableInstances = [];
    _draggedSubtaskContainer = null;
    _wasCollapsed = null;

    setupTaskDragAndDrop(projectId) {
        const container = document.getElementById('project-tasks-list');
        if (!container) return;
        this._initSortable(container, projectId);
    }

    _destroySortables() {
        this._sortableInstances.forEach(s => s.destroy());
        this._sortableInstances = [];
    }

    _initSortable(container, projectId) {
        this._destroySortables();

        const sortableOpts = {
            group: { name: 'tasks', pull: true, put: true },
            animation: 150,
            handle: '.task-drag-handle',
            draggable: '.task-card',
            ghostClass: 'sortable-ghost',
            chosenClass: 'sortable-chosen',
            dragClass: 'sortable-drag',
            delay: 150,
            delayOnTouchOnly: true,
            touchStartThreshold: 5,
            forceFallback: true,
            fallbackOnBody: true,
            swapThreshold: 0.65,
            scrollSensitivity: 60,
            scrollSpeed: 12,
            filter: '.btn-add-task, .task-subtasks, .task-indent-dropzone, .done-section',
            onStart: (evt) => this._onDragStart(evt, container, projectId),
            onEnd: (evt) => this._onDragEnd(evt, container, projectId),
        };

        // Root-level Sortable (top-level tasks)
        const root = new Sortable(container, sortableOpts);
        this._sortableInstances.push(root);

        // Sortable on each subtask container
        container.querySelectorAll('.task-subtasks').forEach(sc => {
            this._initSubtaskSortable(sc, container, projectId);
        });
    }

    _initSubtaskSortable(subtaskContainer, rootContainer, projectId) {
        const sortable = new Sortable(subtaskContainer, {
            group: {
                name: 'tasks',
                pull: true,
                put: (to, from, dragEl) => {
                    // Prevent drop into own subtask container
                    const parentId = to.el.dataset.parentId;
                    if (dragEl.dataset.taskId === parentId) return false;
                    // In global view, prevent cross-project nesting
                    if (!projectId) {
                        const parentCard = to.el.previousElementSibling;
                        if (parentCard?.dataset?.projectId !== dragEl.dataset.projectId) return false;
                    }
                    return true;
                }
            },
            animation: 150,
            handle: '.task-drag-handle',
            draggable: '.task-card',
            ghostClass: 'sortable-ghost',
            chosenClass: 'sortable-chosen',
            dragClass: 'sortable-drag',
            delay: 150,
            delayOnTouchOnly: true,
            touchStartThreshold: 5,
            forceFallback: true,
            fallbackOnBody: true,
            swapThreshold: 0.65,
            filter: '.btn-add-task',
            onStart: (evt) => this._onDragStart(evt, rootContainer, projectId),
            onEnd: (evt) => this._onDragEnd(evt, rootContainer, projectId),
        });
        this._sortableInstances.push(sortable);
    }

    // --- Horizontal drag tracking for indent/outdent ---
    _dragStartX = 0;
    _dragIndent = null; // 'indent' | 'outdent' | null
    _dragPointerHandler = null;

    _onDragStart(evt, container, projectId) {
        // Haptic feedback on mobile
        if (navigator.vibrate) navigator.vibrate(50);

        // Record starting X for horizontal tracking
        const origEvt = evt.originalEvent;
        this._dragStartX = origEvt?.touches?.[0]?.clientX ?? origEvt?.clientX ?? 0;
        this._dragIndent = null;

        // Auto-expand collapsed subtask containers so they can accept drops
        this._wasCollapsed = new Set();
        container.querySelectorAll('.task-subtasks.collapsed').forEach(sc => {
            sc.classList.remove('collapsed');
            this._wasCollapsed.add(sc.dataset.parentId);
            const btn = sc.previousElementSibling?.querySelector('.task-collapse-btn');
            if (btn) btn.classList.remove('collapsed');
        });

        // Hide subtasks of the dragged card to reduce visual noise
        const draggedId = evt.item.dataset.taskId;
        const subtasks = container.querySelector(`.task-subtasks[data-parent-id="${draggedId}"]`);
        if (subtasks) {
            subtasks.classList.add('dragging-parent');
            this._draggedSubtaskContainer = subtasks;
        }

        // Create temporary indent drop zones after each top-level card (except dragged)
        const isInSubtask = evt.item.parentElement.classList.contains('task-subtasks');
        container.querySelectorAll(':scope > .task-card').forEach(card => {
            const taskId = card.dataset.taskId;
            if (taskId === draggedId) return;
            // Skip if this card already has a subtask container
            const existing = container.querySelector(`.task-subtasks[data-parent-id="${taskId}"]`);
            if (existing) return;
            // In global view, only create zone for same project
            if (!projectId && card.dataset.projectId !== evt.item.dataset.projectId) return;

            const zone = document.createElement('div');
            zone.className = 'task-subtasks task-indent-dropzone';
            zone.dataset.parentId = taskId;
            card.parentElement.insertBefore(zone, card.nextSibling);
            this._initSubtaskSortable(zone, container, projectId);
        });

        // Track pointer movement for horizontal feedback
        const INDENT_THRESHOLD = 50;
        this._dragPointerHandler = (e) => {
            const clientX = e.touches?.[0]?.clientX ?? e.clientX ?? 0;
            const deltaX = clientX - this._dragStartX;
            const isCurrentlySubtask = evt.item.parentElement.classList.contains('task-subtasks') || isInSubtask;

            // Clear previous indicators
            container.querySelectorAll('.indent-indicator, .outdent-indicator').forEach(el => {
                el.classList.remove('indent-indicator', 'outdent-indicator');
            });

            if (deltaX > INDENT_THRESHOLD && !isCurrentlySubtask) {
                this._dragIndent = 'indent';
                // Show indent feedback on the fallback clone
                const clone = document.querySelector('.sortable-fallback');
                if (clone) clone.classList.add('indent-indicator');
            } else if (deltaX < -INDENT_THRESHOLD && isCurrentlySubtask) {
                this._dragIndent = 'outdent';
                const clone = document.querySelector('.sortable-fallback');
                if (clone) clone.classList.add('outdent-indicator');
            } else {
                this._dragIndent = null;
            }
        };
        document.addEventListener('touchmove', this._dragPointerHandler, { passive: true });
        document.addEventListener('mousemove', this._dragPointerHandler, { passive: true });
    }

    _onDragEnd(evt, container, projectId) {
        const draggedCard = evt.item;
        const indent = this._dragIndent;

        // Remove pointer tracking
        if (this._dragPointerHandler) {
            document.removeEventListener('touchmove', this._dragPointerHandler);
            document.removeEventListener('mousemove', this._dragPointerHandler);
            this._dragPointerHandler = null;
        }
        this._dragIndent = null;

        try {
            // --- Horizontal hierarchy change (indent/outdent) ---
            if (indent === 'indent') {
                // Find the card above the dragged card in the DOM to use as parent
                let prevEl = draggedCard.previousElementSibling;
                // Skip over subtask containers to find the actual card
                while (prevEl && !prevEl.classList.contains('task-card')) {
                    prevEl = prevEl.previousElementSibling;
                }
                if (prevEl && prevEl.classList.contains('task-card')) {
                    const targetId = prevEl.dataset.taskId;
                    // In global view, check same project
                    if (projectId || prevEl.dataset.projectId === draggedCard.dataset.projectId) {
                        let subtaskContainer = container.querySelector(`.task-subtasks[data-parent-id="${targetId}"]`);
                        if (!subtaskContainer) {
                            subtaskContainer = document.createElement('div');
                            subtaskContainer.className = 'task-subtasks';
                            subtaskContainer.dataset.parentId = targetId;
                            prevEl.parentElement.insertBefore(subtaskContainer, prevEl.nextSibling);
                        }
                        subtaskContainer.appendChild(draggedCard);
                        // Flatten children if dragged card had subtasks
                        if (this._draggedSubtaskContainer) {
                            this._draggedSubtaskContainer.classList.remove('dragging-parent');
                            this._draggedSubtaskContainer.querySelectorAll(':scope > .task-card').forEach(child => {
                                subtaskContainer.appendChild(child);
                            });
                            this._draggedSubtaskContainer.remove();
                            this._draggedSubtaskContainer = null;
                        }
                        if (navigator.vibrate) navigator.vibrate(30);
                    }
                }
            } else if (indent === 'outdent') {
                // Move card out of subtask container to top-level
                const subtasksDiv = draggedCard.closest('.task-subtasks');
                if (subtasksDiv) {
                    const parentEl = subtasksDiv.parentElement;
                    parentEl.insertBefore(draggedCard, subtasksDiv.nextSibling);
                    // Move its subtask container too if it has one
                    if (this._draggedSubtaskContainer) {
                        this._draggedSubtaskContainer.classList.remove('dragging-parent');
                        parentEl.insertBefore(this._draggedSubtaskContainer, draggedCard.nextSibling);
                        this._draggedSubtaskContainer = null;
                    }
                    if (navigator.vibrate) navigator.vibrate(30);
                }
            }

            // --- Handle subtask container of dragged card (non-indent/outdent case) ---
            if (this._draggedSubtaskContainer) {
                this._draggedSubtaskContainer.classList.remove('dragging-parent');
                const newParent = draggedCard.parentElement;

                if (newParent.classList.contains('task-subtasks')) {
                    // Card became a subtask via group drop — flatten its children
                    this._draggedSubtaskContainer.querySelectorAll(':scope > .task-card').forEach(child => {
                        newParent.appendChild(child);
                    });
                    this._draggedSubtaskContainer.remove();
                } else {
                    // Card is still top-level — move subtask container to follow it
                    newParent.insertBefore(this._draggedSubtaskContainer, draggedCard.nextSibling);
                }
                this._draggedSubtaskContainer = null;
            }

            // Re-collapse previously collapsed containers
            if (this._wasCollapsed) {
                this._wasCollapsed.forEach(parentId => {
                    const sc = container.querySelector(`.task-subtasks[data-parent-id="${parentId}"]`);
                    if (sc) {
                        sc.classList.add('collapsed');
                        const btn = sc.previousElementSibling?.querySelector('.task-collapse-btn');
                        if (btn) btn.classList.add('collapsed');
                    }
                });
                this._wasCollapsed = null;
            }
        } finally {
            // ALWAYS clean up — even if errors occurred above
            // Remove any stuck fallback clones (fixes ghost card bug)
            document.querySelectorAll('.sortable-fallback').forEach(el => el.remove());

            // Remove temporary indent drop zones
            container.querySelectorAll('.task-indent-dropzone').forEach(sc => {
                if (!sc.querySelector('.task-card')) {
                    sc.remove();
                } else {
                    // Drop zone received a card — promote it to real subtask container
                    sc.classList.remove('task-indent-dropzone');
                }
            });

            // Remove empty subtask containers
            container.querySelectorAll('.task-subtasks').forEach(sc => {
                if (!sc.querySelector('.task-card') && !sc.querySelector('.btn-add-task')) sc.remove();
            });

            // Clear visual indicators
            container.querySelectorAll('.indent-indicator, .outdent-indicator').forEach(el => {
                el.classList.remove('indent-indicator', 'outdent-indicator');
            });
        }

        // Save via existing API
        if (projectId) {
            this.saveTaskReorder(projectId);
        } else {
            this._saveAllTasksReorder(container);
        }
    }

    async saveTaskReorder(projectId) {
        const container = document.getElementById('project-tasks-list');
        if (!container) return;

        const reorderData = [];
        let sortOrder = 1;

        // Top-level cards (direct children of container)
        container.querySelectorAll(':scope > .task-card').forEach(card => {
            reorderData.push({
                id: parseInt(card.dataset.taskId),
                sort_order: sortOrder++,
                parent_id: null,
            });
        });

        // Subtask containers (only direct children, not inside done-section)
        container.querySelectorAll(':scope > .task-subtasks').forEach(subtaskContainer => {
            const parentCard = subtaskContainer.previousElementSibling;
            if (!parentCard?.classList.contains('task-card')) return;
            const parentId = parseInt(parentCard.dataset.taskId);

            subtaskContainer.querySelectorAll(':scope > .task-card').forEach(card => {
                reorderData.push({
                    id: parseInt(card.dataset.taskId),
                    sort_order: sortOrder++,
                    parent_id: parentId,
                });
            });
        });

        if (reorderData.length === 0) return;

        try {
            await this.api('PUT', `/projects/${projectId}/tasks/reorder`, reorderData);
        } catch (e) {
            this.showToast('Error', 'Failed to reorder tasks', 'error');
            this.loadProjectTasks(projectId);
        }
    }

    showTaskModal(projectId, taskId = null, parentId = null) {
        const isEdit = taskId !== null;
        const title = isEdit ? 'Edit Task' : (parentId ? 'Add Subtask' : 'Add Task');

        const loadAndShow = async () => {
            let task = null;
            if (isEdit) {
                try {
                    task = await this.api('GET', `/projects/${projectId}/tasks/${taskId}`);
                } catch (e) {
                    this.showToast('Error', 'Failed to load task', 'error');
                    return;
                }
            }

            const dueDateValue = task?.due_date?.Valid ? new Date(task.due_date.Time).toISOString().slice(0, 16) : '';

            // Load session history for existing tasks
            let sessionHistoryHtml = '';
            if (isEdit) {
                try {
                    const sessions = await this.api('GET', `/projects/${projectId}/tasks/${taskId}/sessions`);
                    if (sessions && sessions.length > 0) {
                        const sessItems = sessions.map(s => {
                            const date = new Date(s.start_time).toLocaleDateString('en-US', { day: '2-digit', month: '2-digit', hour: '2-digit', minute: '2-digit' });
                            const isActive = s.status === 'running' || s.status === 'starting';
                            const badge = isActive ? '<span class="badge badge-running">running</span>' : `<span class="badge badge-${s.status}">${s.status}</span>`;
                            const nameLabel = s.name ? this.escapeHtml(s.name) : s.id.substring(0, 8);
                            const clickAction = isActive ? `onclick="app.hideModal();app.openTerminal('${s.id}')"` : '';
                            return `<div class="task-session-item ${isActive ? 'active' : ''}" ${clickAction} style="${isActive ? 'cursor:pointer' : ''}">
                                ${badge} <span class="task-session-name">${nameLabel}</span> <span class="task-session-date">${date}</span>
                            </div>`;
                        }).join('');
                        sessionHistoryHtml = `
                            <div class="form-group">
                                <label class="form-label">Sessions</label>
                                <div class="task-session-history">${sessItems}</div>
                            </div>`;
                    }
                } catch (e) { /* ignore */ }
            }

            const content = `
                <form id="task-form">
                    <div class="form-group">
                        <label class="form-label">Title</label>
                        <input type="text" class="form-input" name="title" value="${this.escapeHtml(task?.title || '')}" required placeholder="Task title...">
                    </div>
                    <div class="form-group">
                        <div class="hook-input-label-row">
                            <label class="form-label" style="margin-bottom:0">Description</label>
                            <button type="button" class="btn-icon btn-sm hook-voice-btn" id="task-description-voice-btn" title="Voice input">
                                <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                                    <path d="M12 1a3 3 0 0 0-3 3v8a3 3 0 0 0 6 0V4a3 3 0 0 0-3-3z"></path>
                                    <path d="M19 10v2a7 7 0 0 1-14 0v-2"></path>
                                    <line x1="12" y1="19" x2="12" y2="23"></line>
                                    <line x1="8" y1="23" x2="16" y2="23"></line>
                                </svg>
                            </button>
                        </div>
                        <textarea class="form-input" name="description" rows="3" placeholder="Optional description...">${this.escapeHtml(task?.description || '')}</textarea>
                    </div>
                    <div class="form-row">
                        <div class="form-group">
                            <label class="form-label">Status</label>
                            <select class="form-input" name="status">
                                <option value="todo" ${task?.status === 'todo' ? 'selected' : ''}>Todo</option>
                                <option value="in_progress" ${task?.status === 'in_progress' ? 'selected' : ''}>In Progress</option>
                                <option value="awaiting_approval" ${task?.status === 'awaiting_approval' ? 'selected' : ''}>Awaiting Approval</option>
                                <option value="done" ${task?.status === 'done' ? 'selected' : ''}>Done</option>
                            </select>
                        </div>
                        <div class="form-group">
                            <label class="form-label">Priority</label>
                            <select class="form-input" name="priority">
                                <option value="low" ${task?.priority === 'low' ? 'selected' : ''}>Low</option>
                                <option value="medium" ${(task?.priority === 'medium' || !task) ? 'selected' : ''}>Medium</option>
                                <option value="high" ${task?.priority === 'high' ? 'selected' : ''}>High</option>
                                <option value="urgent" ${task?.priority === 'urgent' ? 'selected' : ''}>Urgent</option>
                            </select>
                        </div>
                    </div>
                    <div class="form-group">
                        <label class="form-label">Due Date</label>
                        <input type="datetime-local" class="form-input" name="due_date" value="${dueDateValue}">
                    </div>
                    ${sessionHistoryHtml}
                </form>
            `;

            const aiBtn = !isEdit ? `<button class="btn btn-primary" style="background:var(--color-ai,#8b5cf6)" onclick="app.createTaskWithAI(${projectId}, ${parentId})">&#10022; Create with AI</button>` : '';

            const actions = `
                <button class="btn btn-secondary" onclick="app.hideModal()">Cancel</button>
                ${aiBtn}
                <button class="btn btn-primary" onclick="app.saveTask(${projectId}, ${taskId}, ${parentId})">
                    ${isEdit ? 'Update' : 'Create'}
                </button>
            `;

            this.showModal(title, content, actions);

            // Setup voice input for description field
            const voiceBtn = document.getElementById('task-description-voice-btn');
            const descTextarea = document.querySelector('#task-form textarea[name="description"]');
            if (voiceBtn && descTextarea && window.voiceInput) {
                voiceBtn.addEventListener('click', (e) => {
                    e.preventDefault();
                    e.stopPropagation();
                    if (window.voiceInput.isRecording) {
                        window.voiceInput.stopRecording();
                        voiceBtn.classList.remove('recording');
                        return;
                    }
                    voiceBtn.classList.add('recording');
                    window.voiceInput.startRecordingWithCallback((text) => {
                        voiceBtn.classList.remove('recording');
                        descTextarea.value = (descTextarea.value ? descTextarea.value + ' ' : '') + text;
                        descTextarea.focus();
                    });
                });
            }
        };

        loadAndShow();
    }

    async viewTaskDetail(projectId, taskId, options = {}) {
        // Detect if this is a refresh of the same task (e.g. from WebSocket update)
        const isRefresh = this._viewingTaskDetail?.projectId === projectId && this._viewingTaskDetail?.taskId === taskId;
        const prevHadDoc = this._viewingTaskDetail?.hasVerificationDoc;
        // Track which task detail is being viewed for WebSocket updates
        this._viewingTaskDetail = { projectId, taskId };

        try {
            const [task, sessions, allTasks, history, documents] = await Promise.all([
                this.api('GET', `/projects/${projectId}/tasks/${taskId}`),
                this.api('GET', `/projects/${projectId}/tasks/${taskId}/sessions`).catch(() => []),
                this.api('GET', `/projects/${projectId}/tasks`).catch(() => []),
                this.api('GET', `/projects/${projectId}/tasks/${taskId}/history?limit=50`).catch(() => []),
                this.api('GET', `/projects/${projectId}/tasks/${taskId}/documents`).catch(() => [])
            ]);

            this._viewingTaskDetail.hasVerificationDoc = !!task.verification_doc_id;
            const ctx = { task, sessions, allTasks, history, documents, projectId, taskId };

            // Build shared markdown content
            const md = this._buildTaskDetailMarkdown(ctx);

            // Build actions and open
            this._openTaskDetail(ctx, md, {
                ...options,
                recordHistory: options.recordHistory ?? !isRefresh
            });

            // On refresh, clear docViewer history to prevent stale states from accumulating.
            // openWithContent pushes old content to history when overlay is already open,
            // which would cause close() to show stale content instead of actually closing.
            if (isRefresh && window.docViewer) {
                window.docViewer._history = [];
            }

            // Auto-open verification doc when transitioning from spinner to doc-ready.
            // This gives the user immediate access to the document with approve/reject buttons.
            if (isRefresh && !prevHadDoc && task.verification_doc_id && task.status === 'awaiting_approval') {
                this._autoOpenVerificationDoc(projectId, taskId, task.verification_doc_id);
            }

        } catch (e) {
            if (options.throwOnError) throw e;
            this.showToast('Error', 'Failed to load task details', 'error');
        }
    }

    // Shared SVG icons for task detail actions
    _taskDetailIcons = {
        edit: '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M11 4H4a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-7"/><path d="M18.5 2.5a2.121 2.121 0 0 1 3 3L12 15l-4 1 1-4 9.5-9.5z"/></svg>',
        fileText: '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8z"/><polyline points="14 2 14 8 20 8"/><line x1="9" y1="13" x2="15" y2="13"/><line x1="9" y1="17" x2="15" y2="17"/></svg>',
        note: '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z"/></svg>',
        ai: '<span style="font-weight:700;font-size:12px;line-height:1;letter-spacing:-0.5px">AI</span>',
        play: '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polygon points="5 3 19 12 5 21 5 3"/></svg>',
        check: '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="20 6 9 17 4 12"/></svg>',
        switchHarness: '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="16 3 21 8 16 13"/><line x1="21" y1="8" x2="7" y2="8"/><polyline points="8 21 3 16 8 11"/><line x1="3" y1="16" x2="17" y2="16"/></svg>',
        session: '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="4 17 10 11 4 5"/><line x1="12" y1="19" x2="20" y2="19"/></svg>',
        trash: '<svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="3 6 5 6 21 6"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/><line x1="10" y1="11" x2="10" y2="17"/><line x1="14" y1="11" x2="14" y2="17"/></svg>',
    };

    _buildTaskDetailMarkdown(ctx) {
        const { task, sessions, allTasks, history, documents, projectId } = ctx;
        const subtasks = (allTasks || []).filter(t => t.parent_id?.Valid && t.parent_id.Int64 === ctx.taskId);
        const isUmbrella = subtasks.length > 0;
        const isAwaitingApproval = task.status === 'awaiting_approval';

        let md = '';

        // Status & Priority
        const statusLabel = (task.status || 'todo').replace(/_/g, ' ');
        const priorityLabel = task.priority || 'medium';
        if (isUmbrella) {
            const doneCount = subtasks.filter(s => s.status === 'done').length;
            md += `**Status:** ${statusLabel} &nbsp;|&nbsp; **Priority:** ${priorityLabel} &nbsp;|&nbsp; **Umbrella:** ${doneCount}/${subtasks.length} completed\n\n`;
        } else {
            md += `**Status:** ${statusLabel} &nbsp;|&nbsp; **Priority:** ${priorityLabel}\n\n`;
        }

        // Awaiting approval notice — spinner DOM element is prepended when generating
        if (isAwaitingApproval) {
            if (task.verification_doc_id) {
                md += `> **Awaiting Approval** — Verification document available. Use the buttons below to approve or reject.\n\n`;
            } else {
                const failedEvent = (history || []).find(e => e.event_type === 'verification_doc_failed');
                if (failedEvent) {
                    md += `> **Awaiting Approval** — Verification document could not be generated. You can still approve or reject manually.\n\n`;
                }
            }
        }

        // Due date
        if (task.due_date?.Valid) {
            const d = new Date(task.due_date.Time);
            const dateStr = d.toLocaleDateString('en-US', { day: '2-digit', month: '2-digit', year: 'numeric', hour: '2-digit', minute: '2-digit' });
            const isOverdue = d < new Date() && task.status !== 'done';
            md += `**Due date:** ${dateStr}${isOverdue ? ' **(OVERDUE)**' : ''}\n\n`;
        }

        // Description
        if (task.description) {
            md += `---\n\n${task.description}\n\n`;
        } else {
            md += `---\n\n*No description.*\n\n`;
        }

        // Subtasks section
        if (isUmbrella) {
            const statusIcons = { done: '[x]', in_progress: '[~]', todo: '[ ]', awaiting_approval: '[?]' };
            md += `---\n\n### Subtasks\n\n`;
            for (const sub of subtasks) {
                const icon = statusIcons[sub.status] || '[ ]';
                const subStatus = sub.status.replace('_', ' ');
                let subDue = '';
                if (sub.due_date?.Valid) {
                    const sd = new Date(sub.due_date.Time);
                    const isSubOverdue = sd < new Date() && sub.status !== 'done';
                    subDue = ` — due: ${sd.toLocaleDateString('en-US', { day: '2-digit', month: '2-digit' })}${isSubOverdue ? ' **(OVERDUE)**' : ''}`;
                }
                md += `- ${icon} **${this.escapeHtml(sub.title)}** *(${subStatus})*${subDue}\n`;
            }
            md += '\n';
        }

        // Session history
        if (sessions && sessions.length > 0) {
            md += `---\n\n### Sessions\n\n`;
            for (const s of sessions) {
                const date = new Date(s.start_time).toLocaleDateString('en-US', { day: '2-digit', month: '2-digit', hour: '2-digit', minute: '2-digit' });
                const name = s.name || s.id.substring(0, 8);
                const isActive = s.status === 'running' || s.status === 'starting';
                const badge = isActive ? '🟢 running' : s.status;
                const sessionId = s.id.substring(0, 8);
                md += `- **${this.escapeHtml(name)}** \`${sessionId}\` — ${badge} — ${date}\n`;
            }
        }

        // Documents section
        if (documents && documents.length > 0) {
            md += `---\n\n### Documents\n\n`;
            for (const doc of documents) {
                const docIcon = doc.type === 'plan' ? '[P]' : doc.type === 'artifact' ? '[A]' : (doc.title.startsWith('Verification') || doc.title.startsWith('Verification') ? '[V]' : '[D]');
                const time = this.relativeTime(doc.created_at);
                const docVersion = doc.type === 'artifact' && doc.status ? ` (${this.escapeHtml(doc.status)})` : '';
                md += `${docIcon} **${this.escapeHtml(doc.title)}**${docVersion} — *${time}* <a href="#" data-action="open-doc" data-doc-id="${this.escapeHtml(doc.id)}" data-doc-type="${this.escapeHtml(doc.type)}" style="color:var(--color-primary);text-decoration:underline;cursor:pointer">Open</a>\n\n`;
            }
        }

        // History timeline
        if (history && history.length > 0) {
            md += `---\n\n### History\n\n`;
            for (const entry of history) {
                const icon = this.taskHistoryIcon(entry.event_type);
                const label = this.taskHistoryLabel(entry);
                const time = this.relativeTime(entry.created_at);
                const docLink = this.taskHistoryDocLink(entry);
                md += `${icon} ${label} — *${time}*${docLink}\n\n`;
            }
        }

        // Project name
        const project = (this.projects || []).find(p => p.id === projectId);
        if (project) {
            md += `\n---\n\n*Project: ${this.escapeHtml(project.name)}*\n`;
        }

        return md;
    }

    // Build the verification spinner card DOM element
    _buildVerificationSpinner(projectId, taskId) {
        const card = document.createElement('div');
        card.className = 'task-verification-spinner';
        card.innerHTML = `
            <div class="spinner"></div>
            <div class="spinner-text">Generating verification document...</div>
            <div class="spinner-subtext">This may take a few seconds</div>
            <button class="btn-skip" data-action="skip-verification">Skip verification</button>
        `;
        return card;
    }

    // Build the verification error card DOM element
    _buildVerificationError(errorMsg) {
        const card = document.createElement('div');
        card.className = 'task-verification-spinner';
        card.innerHTML = `
            <div class="verification-error-icon">&#x26A0;</div>
            <div class="spinner-text" style="color: var(--danger-color, #e74c3c)">Verification document failed</div>
            <div class="spinner-subtext">${this.escapeHtml(errorMsg)}</div>
        `;
        return card;
    }

    // Shared action builders
    _buildEditAction(projectId, taskId) {
        return {
            label: 'Edit',
            role: 'secondary',
            icon: this._taskDetailIcons.edit,
            class: 'btn btn-secondary',
            onClick: () => { window.docViewer.close(); this.showTaskModal(projectId, taskId); }
        };
    }
    _buildApproveAction(projectId, taskId) {
        return {
            label: 'Approve',
            role: 'primary',
            class: 'btn btn-success',
            onClick: async () => {
                try {
                    // Clear state BEFORE the API call so WebSocket events don't trigger stale viewTaskDetail
                    this._viewingTaskDetail = null;
                    if (window.docViewer) window.docViewer._history = [];
                    window.docViewer.close();
                    await this.api('POST', `/projects/${projectId}/tasks/${taskId}/approve`);
                    this.showToast('Success', 'Task approved and marked as done', 'success');
                    this.loadAllTasks();
                } catch (e) { this.showToast('Error', e.message, 'error'); }
            }
        };
    }
    _buildRejectAction(projectId, taskId) {
        return {
            label: 'Reject',
            role: 'primary',
            class: 'btn btn-danger',
            onClick: async () => {
                try {
                    // Clear state BEFORE the API call so WebSocket events don't trigger stale viewTaskDetail
                    this._viewingTaskDetail = null;
                    if (window.docViewer) window.docViewer._history = [];
                    window.docViewer.close();
                    await this.api('POST', `/projects/${projectId}/tasks/${taskId}/reject`);
                    this.showToast('Info', 'Task returned to in_progress', 'info');
                    this.loadAllTasks();
                } catch (e) { this.showToast('Error', e.message, 'error'); }
            }
        };
    }
    _buildViewDocAction(task) {
        return {
            label: 'View Document',
            role: 'secondary',
            icon: this._taskDetailIcons.fileText,
            class: 'btn btn-secondary',
            onClick: () => { window.docViewer.open(task.verification_doc_id); }
        };
    }
    async _autoOpenVerificationDoc(projectId, taskId, docId) {
        try {
            await window.docViewer.open(docId);
        } catch (e) {
            console.error('Failed to auto-open verification doc:', e);
        }
    }
    _buildStatusAction(projectId, taskId, task) {
        const cycle = { 'todo': 'in_progress', 'in_progress': 'awaiting_approval' };
        const next = cycle[task.status] || 'in_progress';
        const nextLabel = next.replace(/_/g, ' ');
        return {
            label: `Mark ${nextLabel}`,
            role: 'primary',
            icon: this._taskDetailIcons.check,
            class: 'btn btn-primary',
            onClick: async () => {
                try {
                    await this.api('PATCH', `/projects/${projectId}/tasks/${taskId}/status`, { status: next });
                    if (next === 'awaiting_approval') {
                        // Don't close — refresh detail to show verification spinner.
                        // WebSocket events will update it when the doc is ready.
                        this.viewTaskDetail(projectId, taskId);
                    } else {
                        window.docViewer.close();
                    }
                    this.showToast('Success', `Task marked as ${nextLabel}`, 'success');
                    this.loadAllTasks();
                } catch (e) { this.showToast('Error', e.message, 'error'); }
            }
        };
    }
    _buildSessionAction(projectId, taskId, activeSession, stoppedSession) {
        if (activeSession) {
            return {
                label: 'Go to Session',
                role: 'primary',
                icon: this._taskDetailIcons.session,
                class: 'btn btn-success',
                onClick: () => { window.docViewer.close(); this.openTerminal(activeSession.id); }
            };
        }
        if (stoppedSession) {
            return {
                label: 'Reopen Session',
                role: 'primary',
                icon: this._taskDetailIcons.session,
                class: 'btn btn-success',
                onClick: async () => {
                    window.docViewer.close();
                    try {
                        const sess = await this.api('POST', `/sessions/${stoppedSession.id}/reopen`);
                        this.showToast('Success', 'Session reopened (continuing conversation)', 'success');
                        this.openTerminal(sess.id, sess, sess.name);
                    } catch (e) {
                        this.showToast('Error', `Failed to reopen session: ${e.message}`, 'error');
                    }
                }
            };
        }
        return {
            label: 'Start Session',
            role: 'primary',
            icon: this._taskDetailIcons.play,
            class: 'btn btn-success',
            onClick: () => { window.docViewer.close(); this.startSessionFromTask(projectId, taskId); }
        };
    }
    _buildSwitchHarnessAction(sessionId) {
        return {
            label: 'Switch Harness…',
            role: 'secondary',
            icon: this._taskDetailIcons.switchHarness,
            class: 'btn btn-secondary',
            onClick: () => {
                window.docViewer.close();
                window.harnessSwitch?.open?.(sessionId, { openAfterSwitch: true });
            }
        };
    }
    _buildNoteAction(projectId, taskId) {
        return {
            label: 'Add Note',
            role: 'secondary',
            icon: this._taskDetailIcons.note,
            class: 'btn btn-secondary',
            onClick: async () => {
                const comment = prompt('Add note:');
                if (comment && comment.trim()) {
                    try {
                        await this.api('POST', `/projects/${projectId}/tasks/${taskId}/history`, { comment: comment.trim() });
                        this.viewTaskDetail(projectId, taskId);
                    } catch (e) { this.showToast('Error', e.message, 'error'); }
                }
            }
        };
    }
    _buildAIAction(projectId, taskId) {
        return {
            label: 'Discuss with AI',
            role: 'secondary',
            icon: this._taskDetailIcons.ai,
            aiAction: true,
            class: 'btn btn-primary',
            onClick: async () => { window.docViewer.close(); await this.discussTaskWithAI(projectId, taskId); }
        };
    }
    _buildDeleteAction(projectId, taskId) {
        return {
            label: 'Delete',
            role: 'secondary',
            icon: this._taskDetailIcons.trash,
            danger: true,
            onClick: () => {
                this.deleteTask(projectId, taskId, {
                    onConfirm: () => window.docViewer.close()
                });
            }
        };
    }

    _openTaskDetail(ctx, md, options = {}) {
        const { task, sessions, history, projectId, taskId } = ctx;
        const isAwaitingApproval = task.status === 'awaiting_approval';
        const isDone = task.status === 'done';
        const activeSession = sessions?.find(s => s.status === 'running' || s.status === 'starting');
        const latestStoppedSession = !activeSession ? sessions?.find(s => s.status === 'stopped' || s.status === 'completed') : null;

        const actions = [];
        let prependElement = null;

        if (isAwaitingApproval) {
            if (!task.verification_doc_id) {
                // Check if there's a verification_doc_failed history event
                const failedEvent = (history || []).find(e => e.event_type === 'verification_doc_failed');
                if (failedEvent) {
                    let errorMsg = 'Unknown error';
                    try { const d = JSON.parse(failedEvent.details || '{}'); errorMsg = d.error || errorMsg; } catch {}
                    prependElement = this._buildVerificationError(errorMsg);
                } else {
                    prependElement = this._buildVerificationSpinner(projectId, taskId);
                }
            }
            if (task.verification_doc_id) {
                actions.push(this._buildViewDocAction(task));
            }
            actions.push(this._buildRejectAction(projectId, taskId));
            actions.push(this._buildApproveAction(projectId, taskId));
        } else if (!isDone) {
            actions.push(this._buildStatusAction(projectId, taskId, task));
            actions.push(this._buildSessionAction(projectId, taskId, activeSession, latestStoppedSession));
            const switchable = activeSession || latestStoppedSession;
            if (switchable) actions.push(this._buildSwitchHarnessAction(switchable.id));
        }

        actions.push(this._buildEditAction(projectId, taskId));
        actions.push(this._buildNoteAction(projectId, taskId));
        actions.push(this._buildAIAction(projectId, taskId));
        actions.push(this._buildDeleteAction(projectId, taskId));

        window.docViewer.openWithContent(task.title, md, {
            actions,
            footerMode: 'split',
            prependElement,
            onClose: () => { this._viewingTaskDetail = null; },
            urlState: { kind: 'task', projectId, taskId },
            recordHistory: options.recordHistory,
            updateURL: options.updateURL
        });
    }

    relativeTime(dateStr) {
        const now = new Date();
        const date = new Date(dateStr);
        const diffMs = now - date;
        const diffSec = Math.floor(diffMs / 1000);
        const diffMin = Math.floor(diffSec / 60);
        const diffHour = Math.floor(diffMin / 60);
        const diffDay = Math.floor(diffHour / 24);

        if (diffSec < 60) return 'just now';
        if (diffMin < 60) return `${diffMin}m ago`;
        if (diffHour < 24) return `${diffHour}h ago`;
        if (diffDay < 7) return `${diffDay}d ago`;
        return date.toLocaleDateString('en-US', { day: '2-digit', month: '2-digit', year: 'numeric', hour: '2-digit', minute: '2-digit' });
    }

    taskHistoryIcon(eventType) {
        const icons = {
            task_created: '**[+]**',
            status_change: '**[~]**',
            priority_change: '**[!]**',
            title_updated: '**[T]**',
            description_updated: '**[D]**',
            due_date_changed: '**[C]**',
            session_linked: '**[L]**',
            session_started: '**[>]**',
            session_ended: '**[x]**',
            suggestion_accepted: '**[A]**',
            suggestion_dismissed: '**[-]**',
            comment_added: '**[N]**',
            task_assigned: '**[=]**',
            parent_changed: '**[P]**',
            verification_doc_created: '**[V]**',
            verification_doc_failed: '**[!]**',
            verification_approved: '**[OK]**',
            verification_auto_approved: '**[AUTO]**',
            verification_rejected: '**[X]**',
            plan_updated: '**[P]**',
            session_unlinked: '**[U]**',
        };
        return icons[eventType] || '**[?]**';
    }

    taskHistoryLabel(entry) {
        let details = {};
        try { details = JSON.parse(entry.details || '{}'); } catch {}

        const labels = {
            task_created: () => `Task created (${details.status || 'todo'}, ${details.priority || 'medium'})`,
            status_change: () => {
                let label = `Status: ${details.old} → ${details.new}`;
                if (details.reason === 'auto_on_link') label += ' (auto)';
                if (details.reason === 'auto_update') label += ' (auto-update)';
                return label;
            },
            priority_change: () => `Priority: ${details.old} → ${details.new}`,
            title_updated: () => `Title updated`,
            description_updated: () => `Description updated`,
            due_date_changed: () => `Due date changed`,
            session_linked: () => `Session linked: ${details.session_name || details.session_id || ''}`,
            session_started: () => `Session started`,
            session_ended: () => details.summary ? `Session ended — ${details.summary}` : `Session ended`,
            suggestion_accepted: () => `Suggestion accepted: ${details.title || details.suggestion_type || ''}`,
            suggestion_dismissed: () => `Suggestion dismissed: ${details.title || details.suggestion_type || ''}`,
            comment_added: () => details.comment || 'Note added',
            task_assigned: () => `Task assigned to session`,
            parent_changed: () => `Parent task changed`,
            verification_doc_created: () => `Verification document generated`,
            verification_doc_failed: () => `Verification document failed: ${details.error || 'unknown error'}`,
            verification_approved: () => details.bulk ? `Verification approved in bulk — task completed` : `Verification approved — task completed`,
            verification_auto_approved: () => `Verification auto-approved by ${details.config_scope || 'resolved'} setting — task completed`,
            verification_rejected: () => `Verification rejected — returned to in_progress`,
            plan_updated: () => details.is_rewrite ? 'Plan rewritten' : 'Plan created',
            session_unlinked: () => `Session unlinked: ${details.session_name || ''}`,
        };

        const fn = labels[entry.event_type];
        return fn ? fn() : entry.event_type;
    }

    taskHistoryDocLink(entry) {
        let details = {};
        try { details = JSON.parse(entry.details || '{}'); } catch {}
        if (entry.event_type === 'verification_doc_created' && details.doc_id) {
            return ` <a href="#" data-action="open-doc" data-doc-id="${this.escapeHtml(details.doc_id)}" data-doc-type="document" style="color:var(--color-primary);text-decoration:underline;cursor:pointer">Open</a>`;
        }
        const sessionId = entry.session_id?.String || entry.session_id;
        if (entry.event_type === 'plan_updated' && sessionId) {
            const sid = sessionId;
            return ` <a href="#" data-action="open-doc" data-doc-id="plan:${this.escapeHtml(sid)}" data-doc-type="plan" style="color:var(--color-primary);text-decoration:underline;cursor:pointer">View plan</a>`;
        }
        return '';
    }

    async openTaskDoc(docId, type, options = {}) {
        if (type === 'plan') {
            const sessionId = docId.replace('plan:', '');
            try {
                const data = await this.api('GET', `/sessions/${sessionId}/plan`);
                if (data?.plan_content) {
                    window.docViewer.openWithContent('Session Plan', data.plan_content, {
                        urlState: { kind: 'plan', sessionId },
                        recordHistory: options.recordHistory,
                        updateURL: options.updateURL
                    });
                } else {
                    this.showToast('Info', 'Empty plan', 'info');
                }
            } catch (e) {
                if (options.throwOnError) throw e;
                this.showToast('Error', 'Failed to load plan', 'error');
            }
        } else {
            await window.docViewer.open(docId, options);
        }
    }

    async discussTaskWithAI(projectId, taskId) {
        if (!window.aiChat) {
            this.showToast('AI Chat not available', '', 'error');
            return;
        }
        try {
            const result = await this.api('POST', '/ai/initiate-task-discussion', {
                project_id: projectId,
                task_id: taskId,
            });
            if (result?.conversation_id) {
                window.aiChat.open();
                window.aiChat.loadConversation(result.conversation_id);
            }
        } catch (e) {
            this.showToast('Error', 'Failed to start AI discussion', 'error');
        }
    }

    async saveTask(projectId, taskId, parentId) {
        const form = document.getElementById('task-form');
        if (!form) return;

        const formData = new FormData(form);
        const data = {
            title: formData.get('title'),
            description: formData.get('description'),
            status: formData.get('status'),
            priority: formData.get('priority'),
            due_date: formData.get('due_date') || '',
        };

        if (parentId) {
            data.parent_id = parentId;
        }

        try {
            if (taskId) {
                await this.api('PUT', `/projects/${projectId}/tasks/${taskId}`, data);
                this.showToast('Success', 'Task updated', 'success');
            } else {
                await this.api('POST', `/projects/${projectId}/tasks`, data);
                this.showToast('Success', 'Task created', 'success');
            }
            this.hideModal();
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async createTaskWithAI(projectId, parentId) {
        const form = document.getElementById('task-form');
        if (!form) return;

        const formData = new FormData(form);
        const payload = {
            project_id: projectId,
            title: formData.get('title') || '',
            description: formData.get('description') || '',
            status: formData.get('status') || 'todo',
            priority: formData.get('priority') || 'medium',
            due_date: formData.get('due_date') || '',
        };
        if (parentId) {
            payload.parent_id = parentId;
        }

        this.hideModal();

        try {
            const result = await this.api('POST', '/ai/initiate-task-creation', payload);
            if (result?.conversation_id) {
                window.aiChat.open();
                window.aiChat.loadConversation(result.conversation_id);
            }
        } catch (e) {
            this.showToast('Error starting AI creation', e.message, 'error');
        }
    }

    // ============ Session-Task Integration ============

    showSkipPermissionsPrompt() {
        return new Promise((resolve) => {
            document.querySelector('.confirm-modal-overlay')?.remove();
            const overlay = document.createElement('div');
            overlay.className = 'confirm-modal-overlay';
            overlay.innerHTML = `
                <div class="confirm-modal" style="max-width: 420px;">
                    <div class="confirm-modal-title" style="color: var(--color-warning, #d29922);">&#9888; Skip Permission Checks?</div>
                    <div class="confirm-modal-message" style="font-size: 13px; line-height: 1.5;">
                        <p style="margin-bottom: 8px;">This session can run with <strong>--dangerously-skip-permissions</strong>.</p>
                        <p style="margin-bottom: 12px; color: var(--text-secondary, #999);">
                            Claude Code will execute <strong>any action</strong> without asking for confirmation,
                            including file writes, deletions, and shell commands.
                        </p>
                        <label style="display: flex; align-items: center; gap: 8px; cursor: pointer; padding: 8px; border: 1px solid var(--color-border); border-radius: 6px; background: var(--color-bg-secondary, #1a1a2e);">
                            <input type="checkbox" id="skip-perms-checkbox">
                            <span>Skip permissions for this session</span>
                        </label>
                    </div>
                    <div class="confirm-modal-actions" style="gap:8px;">
                        <button class="confirm-modal-cancel">Cancel</button>
                        <button class="btn btn-primary" data-action="start">Start Session</button>
                    </div>
                </div>
            `;
            const finish = (val) => { overlay.remove(); resolve(val); };
            overlay.querySelector('.confirm-modal-cancel').addEventListener('click', () => finish(false));
            overlay.addEventListener('click', (e) => { if (e.target === overlay) finish(false); });
            overlay.querySelector('[data-action="start"]').addEventListener('click', () => {
                const checked = overlay.querySelector('#skip-perms-checkbox')?.checked || false;
                finish({ skipPermissions: checked });
            });
            document.body.appendChild(overlay);
        });
    }

    showSessionReopenChoiceModal() {
        return new Promise((resolve) => {
            document.querySelector('.confirm-modal-overlay')?.remove();
            const overlay = document.createElement('div');
            overlay.className = 'confirm-modal-overlay';
            overlay.innerHTML = `
                <div class="confirm-modal">
                    <div class="confirm-modal-title">Previous Session Found</div>
                    <div class="confirm-modal-message">This task has a previous session that was closed. What would you like to do?</div>
                    <div class="confirm-modal-actions" style="gap:8px;flex-wrap:wrap;">
                        <button class="confirm-modal-cancel">Cancel</button>
                        <button class="btn btn-secondary" data-choice="new">New Session</button>
                        <button class="btn btn-secondary" data-choice="switch">Switch Harness…</button>
                        <button class="btn btn-success" data-choice="reopen">Reopen</button>
                    </div>
                </div>
            `;
            const finish = (val) => { overlay.remove(); resolve(val); };
            overlay.querySelector('.confirm-modal-cancel').addEventListener('click', () => finish(null));
            overlay.addEventListener('click', (e) => { if (e.target === overlay) finish(null); });
            overlay.querySelector('[data-choice="reopen"]').addEventListener('click', () => finish('reopen'));
            overlay.querySelector('[data-choice="switch"]').addEventListener('click', () => finish('switch'));
            overlay.querySelector('[data-choice="new"]').addEventListener('click', () => finish('new'));
            document.body.appendChild(overlay);
        });
    }

    async startSessionFromTask(projectId, taskId) {
        try {
            const sessionSummary = await this.api('GET', `/projects/${projectId}/tasks/session-summary`).catch(() => []);
            const taskSummary = (sessionSummary || []).find(s => s.task_id === taskId);

            if (taskSummary?.active_count > 0) {
                this.openTerminal(taskSummary.latest_session);
                return;
            }

            // Prompt for skip-permissions if project allows it
            const project = this.projects.find(p => p.id === projectId);
            let skipPermissions = false;
            if (project?.dangerously_skip_permissions) {
                const permResult = await this.showSkipPermissionsPrompt();
                if (permResult === false) return;
                skipPermissions = permResult.skipPermissions;
            }

            if (taskSummary?.stopped_count > 0 && taskSummary.latest_stopped_session) {
                const choice = await this.showSessionReopenChoiceModal();
                if (!choice) return;
                if (choice === 'switch') {
                    window.harnessSwitch?.open?.(taskSummary.latest_stopped_session, { openAfterSwitch: true });
                    return;
                }
                if (choice === 'reopen') {
                    const sess = await this.api('POST', `/sessions/${taskSummary.latest_stopped_session}/reopen`, {
                        dangerously_skip_permissions: skipPermissions
                    });
                    this.showToast('Success', 'Session reopened', 'success');
                    this.openTerminal(sess.id, sess, sess.name);
                    return;
                }
                // choice === 'new' — fall through to create new session
            }

            const payload = {
                project_id: projectId,
                task_id: taskId,
                auto_start_task_prompt: true
            };
            if (skipPermissions) payload.dangerously_skip_permissions = true;

            const session = await this.api('POST', '/sessions', payload);

            // Mark this session as recently created (protect from restoreTabsFromStorage)
            this.recentlyCreatedSessions.add(session.id);
            setTimeout(() => this.recentlyCreatedSessions.delete(session.id), 5000);

            this.openTerminal(session.id, session, session.name);
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    // ============ All Tasks (Cross-Project) ============

    async loadAllTasks() {
        const container = document.getElementById('all-tasks-list');
        const statsEl = document.getElementById('all-tasks-stats');
        const bulkActionsEl = document.getElementById('all-tasks-bulk-actions');
        if (!container) return;

        const params = new URLSearchParams();
        const status = document.getElementById('filter-status')?.value;
        const priority = document.getElementById('filter-priority')?.value;
        const projectId = document.getElementById('filter-project')?.value;
        const search = document.getElementById('filter-search')?.value;

        if (status) params.set('status', status);
        if (priority) params.set('priority', priority);
        if (projectId) params.set('project_id', projectId);
        if (search) params.set('search', search);

        const queryStr = params.toString() ? `?${params.toString()}` : '';

        try {
            const [data, sessionSummaryRaw] = await Promise.all([
                this.api('GET', `/tasks${queryStr}`),
                this.api('GET', '/tasks/session-summary').catch(() => [])
            ]);
            const tasks = data.tasks || [];
            const summary = data.summary || {};
            this._pruneVisibleTaskApprovalSelection(tasks);
            this._taskSessionSummary = {};
            (sessionSummaryRaw || []).forEach(s => { this._taskSessionSummary[s.task_id] = s; });

            if (statsEl) {
                const total = Object.values(summary).reduce((a, b) => a + b, 0);
                const activeStatus = document.getElementById('filter-status')?.value || '';
                statsEl.innerHTML = `
                    <div class="all-tasks-stat-cards">
                        <div class="stat-card stat-total${activeStatus === '' ? ' active' : ''}" data-filter="" onclick="app.filterByStatus('')"><span class="stat-number">${total}</span><span class="stat-label">Total</span></div>
                        <div class="stat-card stat-todo${activeStatus === 'todo' ? ' active' : ''}" data-filter="todo" onclick="app.filterByStatus('todo')"><span class="stat-number">${summary.todo || 0}</span><span class="stat-label">Todo</span></div>
                        <div class="stat-card stat-progress${activeStatus === 'in_progress' ? ' active' : ''}" data-filter="in_progress" onclick="app.filterByStatus('in_progress')"><span class="stat-number">${summary.in_progress || 0}</span><span class="stat-label">In Progress</span></div>
                        <div class="stat-card stat-approval${activeStatus === 'awaiting_approval' ? ' active' : ''}" data-filter="awaiting_approval" onclick="app.filterByStatus('awaiting_approval')"><span class="stat-number">${summary.awaiting_approval || 0}</span><span class="stat-label">Approval</span></div>
                        <div class="stat-card stat-done${activeStatus === 'done' ? ' active' : ''}" data-filter="done" onclick="app.filterByStatus('done')"><span class="stat-number">${summary.done || 0}</span><span class="stat-label">Done</span></div>
                    </div>
                `;
            }

            this._populateProjectFilter();
            if (bulkActionsEl) {
                const selectedProjectId = Number(document.getElementById('filter-project')?.value) || null;
                bulkActionsEl.innerHTML = this._buildTaskBulkToolbar(
                    'all', tasks, selectedProjectId, (summary.awaiting_approval || 0) > 0
                );
            }

            if (tasks.length === 0) {
                container.innerHTML = '<div class="empty-state">No tasks match your filters.</div>';
                return;
            }

            const projectMap = {};
            (this.projects || []).forEach(p => { projectMap[p.id] = p.name; });

            // Group by parent for hierarchy display
            const topLevel = tasks.filter(t => !t.parent_id?.Valid);
            const children = {};
            tasks.filter(t => t.parent_id?.Valid).forEach(t => {
                const pid = t.parent_id.Int64;
                if (!children[pid]) children[pid] = [];
                children[pid].push(t);
            });

            let html = '';

            if (this._allTasksViewMode === 'grouped') {
                html = this._renderGroupedTasks(tasks, topLevel, children, projectMap);
            } else {
                html = this._renderFlatTasks(tasks, topLevel, children, projectMap);
            }

            container.innerHTML = html;
            container.classList.toggle('grouped-view', this._allTasksViewMode === 'grouped');

            if (this._allTasksViewMode === 'grouped') {
                this._setupGroupedDragAndDrop(container);
            } else {
                this.setupAllTasksDragAndDrop(container);
            }

            this._restoreScrollTop('all-tasks-list', this._viewState['tasks']?.scrollTop);
        } catch (e) {
            if (bulkActionsEl) bulkActionsEl.innerHTML = '';
            container.innerHTML = '<div class="empty-state">Failed to load tasks.</div>';
        }
    }

    _renderFlatTasks(tasks, topLevel, children, projectMap) {
        const activeTopLevel = topLevel.filter(t => t.status !== 'done');
        const doneTopLevel = topLevel.filter(t => t.status === 'done');

        let html = '';
        const renderedIds = new Set();
        let globalOrder = 1;
        for (const task of activeTopLevel) {
            const projectName = projectMap[task.project_id] || `Project #${task.project_id}`;
            const kids = children[task.id] || [];
            const hasKids = kids.length > 0;
            const currentOrder = globalOrder++;
            html += this.renderAllTaskCard(task, projectName, hasKids, 0, 0, currentOrder, kids);
            renderedIds.add(task.id);
            if (hasKids) {
                const collapsed = this._collapsedTasks?.has(task.id) ? ' collapsed' : '';
                html += `<div class="task-subtasks all-tasks-subtasks${collapsed}" data-parent-id="${task.id}">`;
                let subOrder = 1;
                for (const sub of children[task.id]) {
                    const subProjectName = projectMap[sub.project_id] || `Project #${sub.project_id}`;
                    const subIdx = sub.status === 'done' ? 0 : subOrder++;
                    html += this.renderAllTaskCard(sub, subProjectName, false, subIdx, currentOrder);
                    renderedIds.add(sub.id);
                }
                html += '</div>';
            }
        }

        // Render any orphan subtasks whose parent wasn't in the filtered results
        for (const task of tasks) {
            if (!renderedIds.has(task.id) && task.status !== 'done') {
                const projectName = projectMap[task.project_id] || `Project #${task.project_id}`;
                html += this.renderAllTaskCard(task, projectName, false, 0, 0, globalOrder++);
                renderedIds.add(task.id);
            }
        }

        // Done section at the bottom
        const allDone = [...doneTopLevel];
        doneTopLevel.forEach(t => {
            renderedIds.add(t.id);
            (children[t.id] || []).forEach(c => renderedIds.add(c.id));
        });
        for (const task of tasks) {
            if (!renderedIds.has(task.id) && task.status === 'done') {
                allDone.push(task);
            }
        }
        allDone.sort((a, b) => {
            const aKids = children[a.id] || [];
            const bKids = children[b.id] || [];
            const aMax = Math.max(new Date(a.updated_at), ...aKids.map(k => new Date(k.updated_at)));
            const bMax = Math.max(new Date(b.updated_at), ...bKids.map(k => new Date(k.updated_at)));
            return bMax - aMax;
        });
        if (allDone.length > 0) {
            const doneCollapsed = this._doneCollapsed ? ' collapsed' : '';
            const doneCount = allDone.filter(t => !children[t.id]?.length).length;
            html += `
                <div class="done-section">
                    <div class="done-section-header" onclick="app.toggleDoneSection()">
                        <svg class="done-section-chevron${this._doneCollapsed ? ' collapsed' : ''}" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="6 9 12 15 18 9"/></svg>
                        <span class="done-section-title">Completed</span>
                        <span class="done-section-count">${doneCount}</span>
                    </div>
                    <div class="done-section-body${doneCollapsed}">`;
            for (const task of allDone) {
                const projectName = projectMap[task.project_id] || `Project #${task.project_id}`;
                const kids = children[task.id] || [];
                const hasKids = kids.length > 0;
                html += this.renderAllTaskCard(task, projectName, hasKids, 0, 0, 0, kids);
                renderedIds.add(task.id);
                if (hasKids) {
                    const collapsed = this._collapsedTasks?.has(task.id) ? ' collapsed' : '';
                    html += `<div class="task-subtasks all-tasks-subtasks${collapsed}" data-parent-id="${task.id}">`;
                    let subOrder = 1;
                    for (const sub of children[task.id]) {
                        const subProjectName = projectMap[sub.project_id] || `Project #${sub.project_id}`;
                        html += this.renderAllTaskCard(sub, subProjectName, false, subOrder++);
                        renderedIds.add(sub.id);
                    }
                    html += '</div>';
                }
            }
            html += `
                    </div>
                </div>`;
        }
        return html;
    }

    _renderGroupedTasks(tasks, topLevel, children, projectMap) {
        const statusFilter = document.getElementById('filter-status')?.value || '';
        // Group top-level tasks by project_id
        const projectGroups = {};
        for (const task of topLevel) {
            const pid = task.project_id;
            if (!projectGroups[pid]) projectGroups[pid] = [];
            projectGroups[pid].push(task);
        }

        // Also handle orphan subtasks (parent filtered out) — add to their project group
        const topLevelIds = new Set(topLevel.map(t => t.id));
        tasks.filter(t => t.parent_id?.Valid).forEach(t => {
            const parentId = t.parent_id.Int64;
            if (!topLevelIds.has(parentId)) {
                const pid = t.project_id;
                if (!projectGroups[pid]) projectGroups[pid] = [];
                projectGroups[pid].push(t);
            }
        });

        // Sort project groups alphabetically by project name
        const sortedProjectIds = Object.keys(projectGroups).sort((a, b) => {
            const nameA = (projectMap[a] || '').toLowerCase();
            const nameB = (projectMap[b] || '').toLowerCase();
            return nameA.localeCompare(nameB);
        });

        let html = '';

        for (const pid of sortedProjectIds) {
            const groupTasks = projectGroups[pid];
            const projectName = projectMap[pid] || `Project #${pid}`;
            const projectId = parseInt(pid);

            const activeTasks = groupTasks.filter(t => t.status !== 'done');
            const doneTasks = groupTasks.filter(t => t.status === 'done');

            if (activeTasks.length === 0 && (statusFilter !== 'done' || doneTasks.length === 0)) continue;

            // Sort done tasks by most recent updated_at
            doneTasks.sort((a, b) => {
                const aKids = children[a.id] || [];
                const bKids = children[b.id] || [];
                const aMax = Math.max(new Date(a.updated_at), ...aKids.map(k => new Date(k.updated_at)));
                const bMax = Math.max(new Date(b.updated_at), ...bKids.map(k => new Date(k.updated_at)));
                return bMax - aMax;
            });

            const isCollapsed = this._collapsedProjectGroups.has(projectId);
            const activeCount = activeTasks.length;
            const doneCount = doneTasks.length;

            html += `
            <div class="project-group" data-project-id="${pid}">
                <div class="project-group-header" onclick="app.toggleProjectGroup(${pid})">
                    <svg class="project-group-chevron${isCollapsed ? ' collapsed' : ''}" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="6 9 12 15 18 9"/></svg>
                    <span class="project-group-name">${this.escapeHtml(projectName)}</span>
                    <span class="project-group-count">${activeCount}</span>
                    ${doneCount > 0 ? `<span class="project-group-done-count">${doneCount} done</span>` : ''}
                </div>
                <div class="project-group-body${isCollapsed ? ' collapsed' : ''}">`;

            // Render active tasks using project-scope renderTaskCard (uses task.sort_order)
            for (const task of activeTasks) {
                const kids = children[task.id] || [];
                const hasKids = kids.length > 0;
                html += this.renderTaskCard(task, projectId, hasKids, 0, 0, kids, 'all');
                if (hasKids) {
                    const collapsed = this._collapsedTasks?.has(task.id) ? ' collapsed' : '';
                    html += `<div class="task-subtasks${collapsed}" data-parent-id="${task.id}">`;
                    let subOrder = 1;
                    for (const sub of children[task.id]) {
                        const subIdx = sub.status === 'done' ? 0 : subOrder++;
                        html += this.renderTaskCard(sub, projectId, false, subIdx, task.sort_order, [], 'all');
                    }
                    html += '</div>';
                }
            }

            // Done section per project group (always start collapsed)
            if (doneTasks.length > 0) {
                html += `
                    <div class="done-section">
                        <div class="done-section-header" onclick="app.toggleDoneSection(this)">
                            <svg class="done-section-chevron collapsed" width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="6 9 12 15 18 9"/></svg>
                            <span class="done-section-title">Completed</span>
                            <span class="done-section-count">${doneTasks.length}</span>
                        </div>
                        <div class="done-section-body collapsed">`;
                for (const task of doneTasks) {
                    const kids = children[task.id] || [];
                    const hasKids = kids.length > 0;
                    html += this.renderTaskCard(task, projectId, hasKids, 0, 0, kids, 'all');
                    if (hasKids) {
                        const collapsed = this._collapsedTasks?.has(task.id) ? ' collapsed' : '';
                        html += `<div class="task-subtasks${collapsed}" data-parent-id="${task.id}">`;
                        let subOrder = 1;
                        for (const sub of children[task.id]) {
                            html += this.renderTaskCard(sub, projectId, false, subOrder++, 0, [], 'all');
                        }
                        html += '</div>';
                    }
                }
                html += `
                        </div>
                    </div>`;
            }

            html += `</div></div>`; // close .project-group-body and .project-group
        }

        return html;
    }

    toggleProjectGroup(projectId) {
        const pid = parseInt(projectId);
        const group = document.querySelector(`.project-group[data-project-id="${pid}"]`);
        if (!group) return;
        const body = group.querySelector('.project-group-body');
        const chevron = group.querySelector('.project-group-chevron');

        if (this._collapsedProjectGroups.has(pid)) {
            this._collapsedProjectGroups.delete(pid);
            if (body) body.classList.remove('collapsed');
            if (chevron) chevron.classList.remove('collapsed');
        } else {
            this._collapsedProjectGroups.add(pid);
            if (body) body.classList.add('collapsed');
            if (chevron) chevron.classList.add('collapsed');
        }
    }

    _setupGroupedDragAndDrop(container) {
        this._destroySortables();
        container.querySelectorAll('.project-group-body').forEach(groupBody => {
            const pid = parseInt(groupBody.closest('.project-group').dataset.projectId);
            if (!pid) return;

            const sortableOpts = {
                group: { name: `tasks-${pid}`, pull: false, put: false },
                animation: 150,
                handle: '.task-drag-handle',
                draggable: '.task-card',
                ghostClass: 'sortable-ghost',
                chosenClass: 'sortable-chosen',
                dragClass: 'sortable-drag',
                delay: 150,
                delayOnTouchOnly: true,
                touchStartThreshold: 5,
                forceFallback: true,
                fallbackOnBody: true,
                swapThreshold: 0.65,
                scrollSensitivity: 60,
                scrollSpeed: 12,
                filter: '.btn-add-task, .task-subtasks, .task-indent-dropzone, .done-section',
                onStart: (evt) => this._onDragStart(evt, groupBody, pid),
                onEnd: (evt) => this._onDragEnd(evt, groupBody, pid),
            };

            const root = new Sortable(groupBody, sortableOpts);
            this._sortableInstances.push(root);

            // Sortable on each subtask container within this group
            groupBody.querySelectorAll('.task-subtasks').forEach(sc => {
                this._initSubtaskSortable(sc, groupBody, pid);
            });
        });
    }

    renderAllTaskCard(task, projectName, hasChildren = false, subIndex = 0, parentOrder = 0, overrideOrder = 0, childrenList = []) {
        const now = new Date();
        const hasDue = task.due_date?.Valid;
        const isOverdue = hasDue && new Date(task.due_date.Time) < now && task.status !== 'done';
        const isDone = task.status === 'done';

        const priorityClass = `priority-${task.priority}`;
        const overdueClass = isOverdue ? ' task-overdue' : '';
        const doneClass = isDone ? ' task-done' : '';

        let dueDateHtml = '';
        if (hasDue) {
            const d = new Date(task.due_date.Time);
            const dateStr = d.toLocaleDateString('en-US', { day: '2-digit', month: '2-digit' });
            const timeStr = d.toLocaleTimeString('en-US', { hour: '2-digit', minute: '2-digit' });
            const overdueTag = isOverdue ? ' overdue' : '';
            dueDateHtml = `<span class="task-due${overdueTag}">
                <svg width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="10"/><path d="M12 6v6l4 2"/></svg>
                ${dateStr} ${timeStr}
            </span>`;
        }

        const descPreview = task.description ? `<span class="task-description-preview">${this.escapeHtml(task.description.substring(0, 80))}</span>` : '';
        const projectBadge = `<span class="task-project-badge" onclick="event.stopPropagation();app.showProjectDetail(${task.project_id})" title="Go to project">${this.escapeHtml(projectName)}</span>`;

        // Session indicator
        const sessSummary = this._taskSessionSummary?.[task.id];
        let sessionIndicatorHtml = '';
        if (sessSummary?.active_count > 0) {
            sessionIndicatorHtml = `<span class="task-session-indicator active" title="${sessSummary.active_count} active session(s)">
                <svg width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="4 17 10 11 4 5"/><line x1="12" y1="19" x2="20" y2="19"/></svg>
            </span>`;
        } else if (sessSummary?.session_count > 0) {
            sessionIndicatorHtml = `<span class="task-session-indicator past" title="${sessSummary.session_count} past session(s)">
                <svg width="10" height="10" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="12" cy="12" r="10"/><path d="M12 6v6l4 2"/></svg>
            </span>`;
        }

        const startSessionBtn = !isDone ? `
            <button class="btn-icon btn-start-session" onclick="event.stopPropagation();app.startSessionFromTask(${task.project_id}, ${task.id})" title="Start Session">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polygon points="5 3 19 12 5 21 5 3"/></svg>
            </button>` : '';

        // Order number badge (done tasks and subtasks never show order number)
        const hasSubIndex = subIndex > 0 && parentOrder > 0;
        const displayOrder = overrideOrder > 0 ? overrideOrder : task.sort_order;
        const orderNum = (!isDone && !hasSubIndex && displayOrder > 0) ? `<span class="task-order-num">${displayOrder}</span>` : '';
        const subIndexLabel = hasSubIndex ? `<span class="task-sub-index">${parentOrder}.${subIndex}</span>` : '';

        // Collapse button for parent tasks with children
        const collapseBtn = hasChildren ? `
            <button class="btn-icon task-collapse-btn${this._collapsedTasks?.has(task.id) ? ' collapsed' : ''}" onclick="event.stopPropagation();app.toggleTaskCollapse(${task.id})" title="Collapse/Expand">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="6 9 12 15 18 9"/></svg>
            </button>` : '';

        // Umbrella task badge and progress
        let umbrellaHtml = '';
        if (hasChildren && childrenList.length > 0) {
            const total = childrenList.length;
            const done = childrenList.filter(c => c.status === 'done').length;
            const inProg = childrenList.filter(c => c.status === 'in_progress').length;
            const pct = Math.round((done / total) * 100);
            umbrellaHtml = `<span class="task-umbrella-badge" title="${done}/${total} completed, ${inProg} in progress">${done}/${total}</span>
                <span class="task-umbrella-progress"><span class="task-umbrella-progress-bar" style="width:${pct}%"></span></span>`;
        }

        // Drag handle (desktop) - hidden for done tasks
        const dragHandle = isDone ? '' : `
            <div class="task-drag-handle" title="Drag to reorder">
                <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                    <circle cx="8" cy="6" r="1.5"/><circle cx="16" cy="6" r="1.5"/>
                    <circle cx="8" cy="12" r="1.5"/><circle cx="16" cy="12" r="1.5"/>
                    <circle cx="8" cy="18" r="1.5"/><circle cx="16" cy="18" r="1.5"/>
                </svg>
            </div>`;

        const umbrellaClass = hasChildren ? ' task-umbrella' : '';
        const approvalCheckbox = task.status === 'awaiting_approval' ? `
            <label class="task-bulk-checkbox-wrap" title="Select task for bulk approval" onclick="event.stopPropagation()">
                <input class="task-bulk-checkbox" type="checkbox" data-scope="all" data-task-id="${task.id}"
                    ${this._selectedTaskApprovals?.has(task.id) ? 'checked' : ''}
                    onchange="app.toggleTaskApprovalSelection('all', ${task.id}, this.checked)">
            </label>` : '';

        return `
            <div class="task-card${overdueClass}${doneClass}${umbrellaClass}" data-task-id="${task.id}" data-project-id="${task.project_id}">
                ${dragHandle}
                ${approvalCheckbox}
                <div class="task-priority-indicator ${priorityClass}"></div>
                <div class="task-card-body">
                    <div class="task-card-top">
                        ${subIndexLabel}
                        ${orderNum}
                        ${collapseBtn}
                        <span class="task-title" onclick="app.viewTaskDetail(${task.project_id}, ${task.id})" style="cursor:pointer;">${this.escapeHtml(task.title)}</span>
                        ${umbrellaHtml}
                        ${sessionIndicatorHtml}
                        <span class="task-status-badge badge-${task.status}" onclick="app.cycleTaskStatus(${task.project_id}, ${task.id}, '${task.status}')">${task.status.replace('_', ' ')}</span>
                    </div>
                    <div class="task-card-meta">
                        ${projectBadge}
                        ${dueDateHtml}
                        ${descPreview}
                    </div>
                </div>
                <div class="task-card-actions">
                    ${startSessionBtn}
                    <button class="btn-icon" onclick="app.showTaskModal(${task.project_id}, ${task.id})" title="Edit">
                        <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M11 4H4a2 2 0 0 0-2 2v14a2 2 0 0 0 2 2h14a2 2 0 0 0 2-2v-7"/><path d="M18.5 2.5a2.121 2.121 0 0 1 3 3L12 15l-4 1 1-4 9.5-9.5z"/></svg>
                    </button>
                    <button class="btn-icon" onclick="app.duplicateTask(${task.project_id}, ${task.id})" title="Duplicate">
                        <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><rect x="9" y="9" width="13" height="13" rx="2" ry="2"/><path d="M5 15H4a2 2 0 0 1-2-2V4a2 2 0 0 1 2-2h9a2 2 0 0 1 2 2v1"/></svg>
                    </button>
                    <button class="btn-icon" onclick="app.deleteTask(${task.project_id}, ${task.id})" title="Delete">
                        <svg width="12" height="12" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><polyline points="3 6 5 6 21 6"/><path d="M19 6v14a2 2 0 0 1-2 2H7a2 2 0 0 1-2-2V6m3 0V4a2 2 0 0 1 2-2h4a2 2 0 0 1 2 2v2"/></svg>
                    </button>
                </div>
            </div>
        `;
    }

    // Drag-and-drop for global tasks view
    setupAllTasksDragAndDrop(container) {
        if (!container) return;
        this._initSortable(container, null);
    }

    // Save reorder for global tasks view: uses global reorder endpoint
    async _saveAllTasksReorder(container) {
        if (!container) return;

        const items = [];
        let order = 1;

        // Top-level cards (skip done-section)
        container.querySelectorAll(':scope > .task-card').forEach(card => {
            if (card.closest('.done-section')) return;
            items.push({ id: parseInt(card.dataset.taskId), global_sort_order: order++, parent_id: null });
        });

        // Subtask containers (only direct children, not inside done-section)
        container.querySelectorAll(':scope > .task-subtasks').forEach(subtaskContainer => {
            if (subtaskContainer.closest('.done-section')) return;
            const parentCard = subtaskContainer.previousElementSibling;
            const parentId = parentCard?.classList.contains('task-card') ? parseInt(parentCard.dataset.taskId) : null;
            subtaskContainer.querySelectorAll(':scope > .task-card').forEach(card => {
                items.push({ id: parseInt(card.dataset.taskId), global_sort_order: order++, parent_id: parentId });
            });
        });

        if (items.length > 0) {
            try {
                await this.api('PUT', '/tasks/reorder', items);
            } catch (e) {
                console.error('Failed to reorder global tasks:', e);
            }
            this.loadAllTasks();
        }
    }

    _populateProjectFilter() {
        const select = document.getElementById('filter-project');
        if (!select) return;
        if (select.options.length <= 1) {
            (this.projects || []).forEach(p => {
                const opt = document.createElement('option');
                opt.value = p.id;
                opt.textContent = p.name;
                select.appendChild(opt);
            });
        }
        // Apply pending project filter from view state restoration
        if (this._pendingFilterProject) {
            select.value = this._pendingFilterProject;
            this._pendingFilterProject = '';
        }
    }

    setupAllTasksFilters() {
        let searchTimeout = null;
        const searchInput = document.getElementById('filter-search');
        if (searchInput) {
            searchInput.addEventListener('input', () => {
                clearTimeout(searchTimeout);
                searchTimeout = setTimeout(() => {
                    this.loadAllTasks();
                    this._syncURLState({ replace: true });
                }, 300);
            });
        }
        ['filter-status', 'filter-priority', 'filter-project'].forEach(id => {
            const el = document.getElementById(id);
            if (el) el.addEventListener('change', () => {
                this.loadAllTasks();
                this._syncURLState({ replace: true });
            });
        });

        // View mode toggle (grouped vs flat)
        const toggleContainer = document.getElementById('view-mode-toggle');
        if (toggleContainer) {
            toggleContainer.querySelectorAll('.view-mode-btn').forEach(btn => {
                btn.classList.toggle('active', btn.dataset.mode === this._allTasksViewMode);
                btn.addEventListener('click', () => {
                    this._allTasksViewMode = btn.dataset.mode;
                    localStorage.setItem('openpoet-tasks-view-mode', this._allTasksViewMode);
                    toggleContainer.querySelectorAll('.view-mode-btn').forEach(b =>
                        b.classList.toggle('active', b.dataset.mode === this._allTasksViewMode)
                    );
                    this.loadAllTasks();
                    this._syncURLState({ replace: true });
                });
            });
        }
    }

    filterByStatus(status) {
        const select = document.getElementById('filter-status');
        if (select) {
            const current = select.value;
            select.value = (current === status) ? '' : status;
        }
        this.loadAllTasks();
        this._syncURLState({ replace: true });
    }

    // ============ AI Proactive Suggestions ============

    async _loadPendingSuggestions() {
        try {
            const suggestions = await this.api('GET', '/ai/suggestions');
            this._pendingSuggestions = (suggestions || []).map(s => this._normalizeProactive(s));
            this._updateProactiveBadge();
            if (this._pendingSuggestions.length > 0) {
                this._pendingSuggestions.slice(0, 3).reverse().forEach(s => this.showAISuggestion(s));
            }
        } catch (e) { /* ignore */ }
    }

    _updateSuggestionBadge() {
        // Delegate to the proactive badge which uses the server-side unread count
        this._updateProactiveBadge();
    }

    // === AI Proactive Interaction Framework ===

    // Canonical proactive format:
    // { level, proactive_type, title, body, conversation_id, suggestion_id, actions[] }
    // This normalizes legacy AISuggestion DB records to the canonical format.
    _normalizeProactive(raw) {
        // Already in canonical format (from ai_proactive WebSocket)
        if (raw.proactive_type !== undefined && raw.suggestion_id !== undefined) {
            return raw;
        }
        // Legacy AISuggestion from DB: { id, type, title, description, level, conversation_id, ... }
        const typeMap = {
            link_task: 'task_suggestion',
            create_task: 'task_suggestion',
            update_task: 'task_suggestion',
            complete_task: 'task_suggestion',
        };
        return {
            level: raw.level || 'standard',
            proactive_type: typeMap[raw.type] || raw.type || 'task_suggestion',
            title: raw.title || '',
            body: '',
            conversation_id: raw.conversation_id?.Int64 ?? raw.conversation_id ?? null,
            suggestion_id: raw.id || null,
            actions: [
                {label: 'Accept', action: 'accept', style: 'primary'},
                {label: 'Discuss', action: 'discuss', style: 'outline'},
                {label: 'Dismiss', action: 'dismiss', style: 'secondary'},
            ],
        };
    }

    handleAIProactive(data) {
        // Track as pending for badge
        if (!this._pendingSuggestions) this._pendingSuggestions = [];
        if (data.suggestion_id) {
            this._pendingSuggestions.push(data);
        }
        this._updateProactiveBadge();

        // Dispatch based on urgency level
        switch (data.level) {
            case 'critical':
                this._showProactiveCritical(data);
                break;
            case 'subtle':
                this._showProactiveSubtle(data);
                break;
            case 'standard':
            default:
                this.showAISuggestion(data);
                break;
        }

        if (window.aiChat?.isOpen) window.aiChat.refreshPendingSuggestions?.();
    }

    _showProactiveCritical(data) {
        const overlay = document.createElement('div');
        overlay.className = 'ai-proactive-overlay ai-proactive-critical';
        overlay.id = `ai-proactive-critical-${data.conversation_id || Date.now()}`;
        overlay.innerHTML = `
            <div class="ai-proactive-modal ai-proactive-modal-critical">
                <div class="ai-proactive-icon">
                    <svg width="32" height="32" viewBox="0 0 24 24" fill="none" stroke="var(--color-danger)" stroke-width="2">
                        <path d="M10.29 3.86L1.82 18a2 2 0 0 0 1.71 3h16.94a2 2 0 0 0 1.71-3L13.71 3.86a2 2 0 0 0-3.42 0z"/>
                        <line x1="12" y1="9" x2="12" y2="13"/>
                        <line x1="12" y1="17" x2="12.01" y2="17"/>
                    </svg>
                </div>
                <h2 class="ai-proactive-title">${this.escapeHtml(data.title)}</h2>
                <div class="ai-proactive-body">${this.escapeHtml(data.body || '').replace(/\n/g, '<br>')}</div>
                <div class="ai-proactive-actions">
                    ${(data.actions || []).map(a =>
                        `<button class="btn btn-${this.escapeHtml(a.style || 'primary')} btn-sm" data-action="${this.escapeHtml(a.action)}">${this.escapeHtml(a.label)}</button>`
                    ).join('')}
                </div>
            </div>
        `;
        document.body.appendChild(overlay);

        overlay.querySelectorAll('[data-action]').forEach(btn => {
            btn.addEventListener('click', () => {
                const action = btn.dataset.action;
                overlay.remove();
                this._handleProactiveAction(action, data);
            });
        });
    }

    _showProactiveSubtle(data) {
        const container = this._ensureSuggestionContainer();

        const toast = document.createElement('div');
        toast.className = 'ai-proactive-toast';
        toast.id = `ai-proactive-toast-${data.conversation_id || Date.now()}`;
        toast.innerHTML = `
            <div class="ai-proactive-toast-content">
                <span class="ai-proactive-toast-title">${this.escapeHtml(data.title)}</span>
                ${data.conversation_id ? `<a href="#" class="ai-proactive-toast-link" data-conv-id="${data.conversation_id}">View</a>` : ''}
                <button class="ai-proactive-toast-close">&times;</button>
            </div>
        `;

        container.appendChild(toast);

        const link = toast.querySelector('.ai-proactive-toast-link');
        if (link) {
            link.addEventListener('click', (e) => {
                e.preventDefault();
                this.openProactiveConversation(parseInt(link.dataset.convId));
                toast.remove();
            });
        }

        toast.querySelector('.ai-proactive-toast-close')?.addEventListener('click', () => {
            toast.classList.add('ai-proactive-toast-exit');
            setTimeout(() => toast.remove(), 300);
        });

        // Auto-dismiss after 10s
        setTimeout(() => {
            if (toast.parentNode) {
                toast.classList.add('ai-proactive-toast-exit');
                setTimeout(() => toast.remove(), 300);
            }
        }, 10000);
    }

    _handleProactiveAction(action, data) {
        // Always remove the visual notification element from DOM
        this._removeProactiveElement(data);

        switch (action) {
            case 'accept':
                if (data.suggestion_id) this.acceptSuggestion(data.suggestion_id);
                break;
            case 'discuss':
                if (data.suggestion_id) this.discussSuggestion(data.suggestion_id);
                else if (data.conversation_id) this.openProactiveConversation(data.conversation_id);
                break;
            case 'dismiss':
                if (data.suggestion_id) this.dismissSuggestion(data.suggestion_id);
                break;
            case 'open':
                if (data.conversation_id) this.openProactiveConversation(data.conversation_id);
                break;
        }
    }

    _removeProactiveElement(data) {
        const candidates = [
            data.suggestion_id ? `ai-suggestion-${data.suggestion_id}` : null,
            data.conversation_id ? `ai-proactive-critical-${data.conversation_id}` : null,
            data.conversation_id ? `ai-proactive-toast-${data.conversation_id}` : null,
            'ai-suggestion-null',
            'ai-suggestion-undefined',
        ].filter(Boolean);
        for (const id of candidates) {
            const el = document.getElementById(id);
            if (el) {
                el.classList.add('ai-suggestion-exit');
                setTimeout(() => el.remove(), 300);
                return;
            }
        }
    }

    openProactiveConversation(conversationId) {
        if (window.aiChat) {
            window.aiChat.open();
            window.aiChat.loadConversation(conversationId);
        }
    }

    async _updateProactiveBadge() {
        try {
            const result = await this.api('GET', '/ai/unread-count');
            const count = result?.count || 0;
            let badge = document.getElementById('ai-suggestion-badge');
            const toggleBtn = document.getElementById('ai-chat-toggle');
            if (!toggleBtn) return;

            if (count > 0) {
                if (!badge) {
                    badge = document.createElement('span');
                    badge.id = 'ai-suggestion-badge';
                    badge.className = 'ai-suggestion-badge';
                    toggleBtn.appendChild(badge);
                }
                badge.textContent = count > 9 ? '9+' : count;
                badge.style.display = '';
            } else if (badge) {
                badge.style.display = 'none';
            }
        } catch (e) { /* ignore */ }
    }

    _ensureSuggestionContainer() {
        let container = document.getElementById('ai-suggestions-container');
        if (!container) {
            container = document.createElement('div');
            container.id = 'ai-suggestions-container';
            container.className = 'ai-suggestions-container';
            document.body.appendChild(container);
        }
        return container;
    }

    // Renders a standard-level proactive notification card.
    // Expects canonical format: { level, proactive_type, title, body, conversation_id, suggestion_id, actions[] }
    showAISuggestion(data) {
        const container = this._ensureSuggestionContainer();
        const sugId = data.suggestion_id;

        // Store for discuss/accept/dismiss
        if (!this._suggestionCache) this._suggestionCache = {};
        if (sugId) this._suggestionCache[sugId] = data;

        // Limit visible cards to 3
        while (container.children.length >= 3) {
            container.removeChild(container.firstChild);
        }

        const typeLabels = {
            task_suggestion: 'Task Suggestion',
            memory_doc_update: 'Memory Doc',
            insight: 'Insight',
            alert: 'Alert'
        };
        const typeLabel = typeLabels[data.proactive_type] || data.proactive_type || 'AI';

        const card = document.createElement('div');
        card.className = 'ai-suggestion-card';
        card.id = `ai-suggestion-${sugId}`;

        card.innerHTML = `
            <div class="ai-suggestion-header">
                <svg width="14" height="14" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><path d="M12 2a7 7 0 0 1 7 7c0 2.5-1.5 4.5-3 6-1 1-1.5 2.5-1.5 4h-5c0-1.5-.5-3-1.5-4-1.5-1.5-3-3.5-3-6a7 7 0 0 1 7-7z"/><path d="M9 21h6"/><path d="M10 24h4"/></svg>
                <span class="ai-suggestion-type">${this.escapeHtml(typeLabel)}</span>
                <button class="ai-suggestion-close" onclick="app._handleProactiveAction('dismiss', ${this.escapeHtml(JSON.stringify({suggestion_id: sugId, conversation_id: data.conversation_id}))})">&times;</button>
            </div>
            <div class="ai-suggestion-body">
                <div class="ai-suggestion-title">${this.escapeHtml(data.title)}</div>
            </div>
            <div class="ai-suggestion-actions">
                ${(data.actions || []).map(a =>
                    `<button class="btn btn-${this.escapeHtml(a.style || 'primary')} btn-sm" onclick="app._handleProactiveAction('${this._escapeAttr(a.action)}', ${this.escapeHtml(JSON.stringify({suggestion_id: sugId, conversation_id: data.conversation_id}))})">${this.escapeHtml(a.label)}</button>`
                ).join('')}
            </div>
        `;

        container.appendChild(card);

        // Auto-hide card after 30s (stays accessible via AI panel history)
        setTimeout(() => {
            const el = document.getElementById(`ai-suggestion-${sugId}`);
            if (el) {
                el.classList.add('ai-suggestion-exit');
                setTimeout(() => el.remove(), 300);
            }
        }, 30000);
    }

    async acceptSuggestion(id) {
        try {
            await this.api('POST', `/ai/suggestions/${id}/accept`);
            this._removeSuggestionFromPending(id);
            const el = document.getElementById(`ai-suggestion-${id}`);
            if (el) {
                el.classList.add('ai-suggestion-exit');
                setTimeout(() => el.remove(), 300);
            }
            this.showToast('AI Suggestion', 'Suggestion accepted', 'success');
            // Refresh suggestions in chat panel if open
            if (window.aiChat?.isOpen) window.aiChat.refreshPendingSuggestions?.();
        } catch (e) {
            this.showToast('Error', e.message, 'error');
        }
    }

    async dismissSuggestion(id) {
        try {
            await this.api('POST', `/ai/suggestions/${id}/dismiss`);
        } catch (e) { /* ignore */ }
        this._removeSuggestionFromPending(id);
        const el = document.getElementById(`ai-suggestion-${id}`);
        if (el) {
            el.classList.add('ai-suggestion-exit');
            setTimeout(() => el.remove(), 300);
        }
        // Refresh suggestions in chat panel if open
        if (window.aiChat?.isOpen) window.aiChat.refreshPendingSuggestions?.();
    }

    async discussSuggestion(id) {
        if (!window.aiChat) return;

        try {
            // Server creates/returns a proactive conversation with the assistant's first message
            const result = await this.api('POST', `/ai/suggestions/${id}/discuss`);
            if (result?.conversation_id) {
                window.aiChat.open();
                await window.aiChat.loadConversation(result.conversation_id);
            }
        } catch (e) {
            this.showToast('Error', e.message || 'Failed to open discussion', 'error');
        }

        // Remove the card (chat takes over)
        this._removeSuggestionFromPending(id);
        const el = document.getElementById(`ai-suggestion-${id}`);
        if (el) {
            el.classList.add('ai-suggestion-exit');
            setTimeout(() => el.remove(), 300);
        }
    }

    _removeSuggestionFromPending(id) {
        if (this._pendingSuggestions) {
            this._pendingSuggestions = this._pendingSuggestions.filter(s => s.id !== id);
            this._updateSuggestionBadge();
        }
        if (this._suggestionCache) {
            delete this._suggestionCache[id];
        }
    }
}

// Global confirm modal - replaces native confirm() across the entire system
function showConfirmModal(title, message, onConfirm, confirmLabel = 'Confirm', onCancel = null, cancelLabel = 'Cancel') {
    document.querySelector('.confirm-modal-overlay')?.remove();

    const overlay = document.createElement('div');
    overlay.className = 'confirm-modal-overlay';
    overlay.innerHTML = `
        <div class="confirm-modal">
            <div class="confirm-modal-title">${title}</div>
            <div class="confirm-modal-message">${message}</div>
            <div class="confirm-modal-actions">
                <button class="confirm-modal-cancel">${cancelLabel}</button>
                <button class="confirm-modal-confirm">${confirmLabel}</button>
            </div>
        </div>
    `;

    const dismiss = async (confirmed) => {
        overlay.remove();
        if (confirmed) {
            await onConfirm();
        } else if (onCancel) {
            await onCancel();
        }
    };

    overlay.querySelector('.confirm-modal-cancel').addEventListener('click', () => dismiss(false));
    overlay.addEventListener('click', (e) => { if (e.target === overlay) dismiss(false); });
    overlay.querySelector('.confirm-modal-confirm').addEventListener('click', () => dismiss(true));

    document.body.appendChild(overlay);
}
window.showConfirmModal = showConfirmModal;

// Initialize app
const app = new OpenPoet();
window.app = app;
