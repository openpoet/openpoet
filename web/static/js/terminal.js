// Terminal Manager using xterm.js - Multi-Terminal Support
var flog = window.flog || ((...a) => console.log(...a));

class TerminalManager {
    constructor(containerWrapperId) {
        this.containerWrapperId = containerWrapperId || 'terminal-containers-wrapper';
        this.terminals = new Map(); // sessionId -> { terminal, container, ws, sessionName, fitAddon, status }
        this.activeSessionId = null;
        this.structuredViewActive = new Map(); // sessionId -> boolean
        this._switchingSessions = new Set(); // sessions switching harnesses: they take no input
        this._sentInput = new Map(); // sessionId -> recent messages, each with the prompt as it was before it
        this._knownInput = new Map(); // sessionId -> string — trusted source of what's in the terminal prompt
        this._codexCommandSeq = 1;
        this._codexCommandPending = new Map();
        this._codexState = new Map();
        this._codexTranscriptLoaded = new Set();
        this._codexTranscriptLoading = new Map();
        this._codexTranscriptRetryTimers = new Map();
        this.codexSlashPalette = new CodexSlashPalette(this);
        console.log('TerminalManager initialized for multi-terminal support');

        document.addEventListener('visibilitychange', () => {
            if (document.hidden) {
                this.releaseAllResize();
            } else {
                this.resumeActiveResize();
            }
        });
        let codexChromeResizeTimer = null;
        window.addEventListener('resize', () => {
            clearTimeout(codexChromeResizeTimer);
            codexChromeResizeTimer = setTimeout(() => this._syncCodexAgentChrome(), 120);
        });
    }

    _codexDefaultState(sessionId) {
        const termData = this.terminals.get(sessionId);
        return {
            sessionId,
            phase: termData?.status === 'connecting' ? 'starting' : 'idle',
            detail: termData?.status === 'connecting' ? 'Connecting to Codex' : 'Waiting for instructions',
            model: '',
            reasoningEffort: '',
            serviceTier: '',
            approvalPolicy: '',
            sandboxMode: '',
            threadId: '',
            activeTurn: false,
            activeProcessCount: 0,
            activeCommandProcesses: [],
            lastInputTokens: 0,
            lastOutputTokens: 0
        };
    }

    _syncCodexAgentChrome() {
        const sessionId = this.activeSessionId;
        const active = !!sessionId && this.isCodexAppServerSession(sessionId);

        if (!active) {
            return;
        }

        this.structuredViewActive.set(sessionId, true);
        const termData = this.terminals.get(sessionId);
        if (termData) {
            termData.container.classList.remove('active');
            termData.terminal?.blur?.();
        }
        window.structuredView?.showCodex?.(sessionId);
        this._updateStructuredViewButton(true);

        if (!this._codexState.has(sessionId)) {
            this._codexState.set(sessionId, this._codexDefaultState(sessionId));
        }
        this.refreshCodexState(sessionId);
        this.refreshCodexTranscript(sessionId);
    }

    _handleCodexState(sessionId, state) {
        if (!sessionId || !state) return;
        this._codexState.set(sessionId, { ...this._codexDefaultState(sessionId), ...state });
        window.structuredView?.updateCodexState?.(sessionId, this._codexState.get(sessionId));
    }

    async refreshCodexTranscript(sessionId, options = {}) {
        if (!this.isCodexAppServerSession(sessionId)) return;
        const force = !!options.force;
        if (!force && this._codexTranscriptLoaded.has(sessionId)) return;
        const existing = this._codexTranscriptLoading.get(sessionId);
        if (existing) return existing;
        const load = this._loadCodexTranscript(sessionId, force);
        this._codexTranscriptLoading.set(sessionId, load);
        try {
            await load;
        } finally {
            if (this._codexTranscriptLoading.get(sessionId) === load) {
                this._codexTranscriptLoading.delete(sessionId);
            }
        }
    }

    async _loadCodexTranscript(sessionId, force = false) {
        try {
            const prior = await window.structuredView?.loadPriorSegments?.(sessionId);
            const result = await this.requestCodexCommand(sessionId, 'ui/transcript', {});
            const events = Array.isArray(result?.events) ? result.events : [];
            if (events.length > 0 || (Array.isArray(prior) && prior.length > 0)) {
                this.applyCodexTranscriptSnapshot(sessionId, result);
            } else if (!force) {
                this._scheduleCodexTranscriptRetry(sessionId, 1200);
            }
            this._codexTranscriptLoaded.add(sessionId);
        } catch (err) {
            this._codexTranscriptLoaded.delete(sessionId);
            this._scheduleCodexTranscriptRetry(sessionId, 1200);
        }
    }

    applyCodexTranscriptSnapshot(sessionId, transcript) {
        const events = Array.isArray(transcript?.events) ? transcript.events : null;
        if (!events) return false;
        window.structuredView?.loadCodexTranscriptSnapshot?.(sessionId, transcript);
        this._codexTranscriptLoaded.add(sessionId);
        return true;
    }

    _scheduleCodexTranscriptRetry(sessionId, delay) {
        if (!sessionId || !this.terminals.has(sessionId) || this._codexTranscriptRetryTimers.has(sessionId)) return;
        const timer = setTimeout(() => {
            this._codexTranscriptRetryTimers.delete(sessionId);
            if (!this.terminals.has(sessionId)) return;
            this.refreshCodexTranscript(sessionId, { force: true });
        }, delay);
        this._codexTranscriptRetryTimers.set(sessionId, timer);
    }

    refreshCodexState(sessionId) {
        if (!this.isCodexAppServerSession(sessionId)) return;
        const termData = this.terminals.get(sessionId);
        if (!termData?.ws || termData.ws.readyState !== WebSocket.OPEN) return;
        this.requestCodexCommand(sessionId, 'ui/status', {})
            .then(state => this._handleCodexState(sessionId, state))
            .catch(() => {});
    }

    _isCodexTurnActive(sessionId) {
        const state = this._codexState.get(sessionId);
        return !!(state?.activeTurn || state?.activeTurnId);
    }

    async stopCodexTurn(sessionId = this.activeSessionId) {
        if (!sessionId || !this.isCodexAppServerSession(sessionId)) return;
        try {
            await this.requestCodexCommand(sessionId, 'turn/stop', {});
            this.refreshCodexState(sessionId);
        } catch (err) {
            window.app?.showToast?.('Codex', err.message || 'Failed to stop turn', 'error');
        }
    }

    _handleCodexInterruptInput(sessionId, data) {
        if (!this.isCodexAppServerSession(sessionId)) return false;
        if (data !== '\x1b' && data !== '\x03') return false;
        if (!this._isCodexTurnActive(sessionId)) return false;
        this.stopCodexTurn(sessionId);
        return true;
    }

    _escapeHTML(value) {
        return String(value ?? '').replace(/[&<>"']/g, ch => ({
            '&': '&amp;',
            '<': '&lt;',
            '>': '&gt;',
            '"': '&quot;',
            "'": '&#39;'
        }[ch]));
    }

    // Create a new terminal container for a session
    createTerminalContainer(sessionId) {
        const wrapper = document.getElementById(this.containerWrapperId);
        if (!wrapper) {
            console.error(`Terminal wrapper ${this.containerWrapperId} not found!`);
            return null;
        }

        const container = document.createElement('div');
        container.id = `terminal-container-${sessionId}`;
        container.className = 'terminal-container';
        wrapper.appendChild(container);
        return container;
    }

    showConnectingOverlay(sessionId) {
        const container = document.getElementById(`terminal-container-${sessionId}`);
        if (!container) return;
        const overlay = document.createElement('div');
        overlay.className = 'terminal-connecting-overlay';
        overlay.id = `terminal-connecting-${sessionId}`;
        overlay.innerHTML = `
            <div class="terminal-connecting-box">
                <div class="terminal-connecting-spinner"></div>
                <div class="terminal-connecting-text">Starting session...</div>
                <div class="terminal-connecting-sub">Establishing connection</div>
            </div>`;
        container.appendChild(overlay);
    }

    dismissConnectingOverlay(sessionId) {
        const overlay = document.getElementById(`terminal-connecting-${sessionId}`);
        if (overlay) {
            overlay.classList.add('fade-out');
            setTimeout(() => overlay.remove(), 300);
        }
    }

    // Connect to a session (create new terminal if doesn't exist)
    async connect(sessionId, sessionName, sessionMeta = null) {
        console.log('TerminalManager.connect called with:', sessionId, sessionName);

        // If already connected to this session, just switch to it
        if (this.terminals.has(sessionId)) {
            console.log('Terminal for session already exists, switching to it');
            this.switchToSession(sessionId);
            return;
        }

        // Create new terminal instance
        const container = this.createTerminalContainer(sessionId);
        if (!container) return;

        // Check if Terminal class exists
        if (typeof Terminal === 'undefined') {
            console.error('xterm.js Terminal class not found!');
            return;
        }

        const termTheme = window.openPoetTheme ? window.openPoetTheme.getTerminalTheme() : {
            background: '#0f0f1a', foreground: '#e4e4e7', cursor: '#6366f1',
            selection: 'rgba(99, 102, 241, 0.3)', black: '#1a1a2e', red: '#ef4444',
            green: '#22c55e', yellow: '#f59e0b', blue: '#3b82f6', magenta: '#a855f7',
            cyan: '#06b6d4', white: '#e4e4e7', brightBlack: '#3a3a5a', brightRed: '#f87171',
            brightGreen: '#4ade80', brightYellow: '#fbbf24', brightBlue: '#60a5fa',
            brightMagenta: '#c084fc', brightCyan: '#22d3ee', brightWhite: '#ffffff'
        };
        const terminal = new Terminal({
            theme: termTheme,
            fontFamily: '"Monaco", "Menlo", "Ubuntu Mono", "Consolas", monospace',
            fontSize: 14,
            lineHeight: 1.2,
            cursorBlink: true,
            cursorStyle: 'bar',
            scrollback: 10000,
            tabStopWidth: 4,
            // Lets Mac users Alt+drag to force a native selection even when
            // Claude Code's mouse tracking is active (selection mode OFF).
            macOptionClickForcesSelection: true
        });

        // Load addons
        const fitAddon = new FitAddon.FitAddon();
        terminal.loadAddon(fitAddon);

        const webLinksAddon = new WebLinksAddon.WebLinksAddon();
        terminal.loadAddon(webLinksAddon);

        // Open terminal in container
        terminal.open(container);

        // Show connecting overlay (dismissed on buffer fetch, first output, or timeout)
        this.showConnectingOverlay(sessionId);
        setTimeout(() => this.dismissConnectingOverlay(sessionId), 10000);

        // A switch that ended while this session had no tab was never told to
        // the page; the server repeats the state to whoever connects during one.
        this._switchingSessions.delete(sessionId);

        // Create WebSocket connection
        const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
        const ws = new WebSocket(`${protocol}//${window.location.host}/ws/session/${sessionId}`);

        // Store terminal instance
        this.terminals.set(sessionId, {
            terminal,
            container,
            ws,
            sessionName: sessionName || sessionId.substring(0, 8),
            fitAddon,
            status: 'connecting',
            sessionId,
            backend: sessionMeta?.backend || window.app?.sessions?.find?.(s => s.id === sessionId)?.backend || '',
            codexRuntime: sessionMeta?.codex_runtime || window.app?.sessions?.find?.(s => s.id === sessionId)?.codex_runtime || '',
            harness: sessionMeta?.harness || window.app?.sessions?.find?.(s => s.id === sessionId)?.harness || '',
            isRemote: window.app?._isRemoteSession?.(sessionId) || false
        });
        if (this.isCodexAppServerSession(sessionId)) {
            this._codexState.set(sessionId, this._codexDefaultState(sessionId));
        }

        // Set up WebSocket handlers
        this.setupWebSocket(sessionId, ws, terminal);

        // Switch to this terminal
        this.switchToSession(sessionId);

        // Use ResizeObserver to re-fit terminal whenever the wrapper changes size.
        // This handles: initial layout settling, orientation changes, bars appearing,
        // window resize, and any other layout shift.
        const wrapper = document.getElementById(this.containerWrapperId);
        let fitDebounce = null;
        const resizeObserver = new ResizeObserver(() => {
            if (this.activeSessionId === sessionId) {
                clearTimeout(fitDebounce);
                fitDebounce = setTimeout(() => {
                    const td = this.terminals.get(sessionId);
                    if (td) this.safeFit(td);
                }, 50);
            }
        });
        if (wrapper) {
            resizeObserver.observe(wrapper);
        }

        // Store for cleanup
        this.terminals.get(sessionId).resizeObserver = resizeObserver;

        // Initial fit after layout has settled
        requestAnimationFrame(() => {
            requestAnimationFrame(() => {
                const td = this.terminals.get(sessionId);
                if (td) this.safeFit(td);
            });
        });

        // On mobile, schedule additional fits to handle late layout settling.
        // The initial double-rAF may fire before fonts load or bars finish
        // animating, causing a column mismatch with the PTY.
        if (window.innerWidth <= 768) {
            setTimeout(() => {
                const td = this.terminals.get(sessionId);
                if (td) this.safeFit(td);
            }, 300);
            setTimeout(() => {
                const td = this.terminals.get(sessionId);
                if (td) this.safeFit(td);
            }, 800);
        }

        // History replay from the WebSocket starts arriving immediately after
        // setupWebSocket and lands on the still-default 80x24 grid before the
        // double-rAF fit runs. Force a full repaint a beat after the replay
        // settles so the DOM renderer re-tracks the post-fit geometry.
        setTimeout(() => {
            const td = this.terminals.get(sessionId);
            if (!td?.terminal) return;
            td.terminal.refresh(0, td.terminal.rows - 1);
        }, 1500);

        // Setup mobile touch scroll with momentum
        if (window.innerWidth <= 768) {
            this.setupMobileTouchScroll(sessionId);
        }
    }

    // Mobile touch scroll with momentum/inertia
    setupMobileTouchScroll(sessionId) {
        const termData = this.terminals.get(sessionId);
        if (!termData) return;

        const container = termData.container;
        const terminal = termData.terminal;

        let touchStartY = 0;
        let lastTouchY = 0;
        let lastTouchTime = 0;
        let velocity = 0;
        let momentumRAF = null;
        let trackingPoints = []; // Store recent touch points for velocity calculation

        const cancelMomentum = () => {
            if (momentumRAF) {
                cancelAnimationFrame(momentumRAF);
                momentumRAF = null;
            }
        };

        container.addEventListener('touchstart', (e) => {
            cancelMomentum();
            if (e.touches.length !== 1) return;
            touchStartY = e.touches[0].clientY;
            lastTouchY = touchStartY;
            lastTouchTime = Date.now();
            velocity = 0;
            trackingPoints = [{ y: touchStartY, time: lastTouchTime }];
        }, { passive: true });

        container.addEventListener('touchmove', (e) => {
            if (e.touches.length !== 1) return;
            const currentY = e.touches[0].clientY;
            const now = Date.now();
            const deltaY = lastTouchY - currentY; // positive = scroll down

            // Scroll by pixel amount converted to lines (approx 17px per line)
            const lineHeight = 17;
            if (Math.abs(deltaY) >= lineHeight) {
                const lines = Math.round(deltaY / lineHeight);
                this._scrollTerminal(termData, lines);
                lastTouchY = currentY;
            }

            // Track points for velocity (keep last 100ms of points)
            trackingPoints.push({ y: currentY, time: now });
            while (trackingPoints.length > 0 && now - trackingPoints[0].time > 100) {
                trackingPoints.shift();
            }

            lastTouchTime = now;
        }, { passive: true });

        container.addEventListener('touchend', (e) => {
            if (trackingPoints.length < 2) return;

            // Calculate velocity from recent tracking points
            const first = trackingPoints[0];
            const last = trackingPoints[trackingPoints.length - 1];
            const dt = last.time - first.time;
            if (dt === 0) return;

            velocity = (first.y - last.y) / dt; // pixels per ms (positive = scrolling down)

            // Only apply momentum if velocity is significant
            if (Math.abs(velocity) < 0.3) return;

            // Cap velocity
            velocity = Math.max(-8, Math.min(8, velocity));

            const lineHeight = 17;
            const friction = 0.95;
            const minVelocity = 0.05;

            const applyMomentum = () => {
                velocity *= friction;

                if (Math.abs(velocity) < minVelocity) {
                    momentumRAF = null;
                    return;
                }

                // Convert velocity to lines
                const pixelDelta = velocity * 16; // 16ms per frame
                const lines = Math.round(pixelDelta / lineHeight);
                if (lines !== 0) {
                    this._scrollTerminal(termData, lines);
                }

                momentumRAF = requestAnimationFrame(applyMomentum);
            };

            momentumRAF = requestAnimationFrame(applyMomentum);
        }, { passive: true });

        // Store cleanup function
        termData._cancelMomentum = cancelMomentum;
    }

    // Setup WebSocket handlers
    setupWebSocket(sessionId, ws, terminal) {
        const termData = this.terminals.get(sessionId);
        if (!termData) return;

        ws.onopen = async () => {
            console.log(`WebSocket connected for session: ${sessionId}`);
            if (!this.isCodexAppServerSession(sessionId)) {
                terminal.writeln('\x1b[32mConnected to session\x1b[0m');
            }
            ws.send(JSON.stringify({ type: 'subscribe', channel: `session:${sessionId}` }));

            // Report our current terminal dimensions immediately so the
            // server's min-size logic for multi-client sessions can include
            // us. The initial double-rAF fit usually runs before the WS
            // finishes opening, so the `terminal.onResize` it fires gets
            // dropped (`ws.readyState !== OPEN`) and the server never learns
            // our size unless the layout subsequently shifts. Send whatever
            // dimensions we have now; later fits will refine the value.
            this._sendResize(termData, terminal.cols, terminal.rows, true);

            // Update status to running
            this.updateSessionStatus(sessionId, 'running');
            this.refreshCodexState(sessionId);
            if (this.isCodexAppServerSession(sessionId)) {
                await this.refreshCodexTranscript(sessionId);
                this.dismissConnectingOverlay(sessionId);
            }

            // Fetch buffered output to restore history
            if (!this.isCodexAppServerSession(sessionId)) {
                try {
                    console.log('Fetching output buffer for session:', sessionId);
                    const response = await fetch(`/api/sessions/${sessionId}/output`);
                    console.log('Buffer fetch response:', response.status, response.ok);
                    if (response.ok) {
                        const arrayBuffer = await response.arrayBuffer();
                        console.log('Buffer size:', arrayBuffer.byteLength, 'bytes');
                        if (arrayBuffer.byteLength > 0) {
                            const text = new TextDecoder().decode(arrayBuffer);
                            console.log('Buffer text length:', text.length, 'chars');
                            // Clear terminal and reset cursor before replaying buffer
                            terminal.write('\x1b[2J\x1b[H');
                            terminal.writeln('\x1b[33m--- Session History ---\x1b[0m');
                            terminal.write(text);
                            // Ensure we land at the latest output after replaying history
                            terminal.scrollToBottom();
                        } else {
                            console.log('Buffer is empty');
                        }
                    } else {
                        console.warn('Buffer fetch failed with status:', response.status);
                    }
                } catch (err) {
                    console.error('Failed to fetch session output buffer:', err);
                }
            }

            // Buffer fetch done (or failed) — dismiss the connecting overlay.
            // Previously the overlay only dismissed on the first session_output
            // WebSocket message, which never arrives if the session is idle.
            this.dismissConnectingOverlay(sessionId);

            // Recover pending hook state from backend
            try {
                const hookResp = await fetch(`/api/hooks/pending/${sessionId}`);
                if (hookResp.ok) {
                    const hookState = await hookResp.json();
                    if (window.hookManager) {
                        window.hookManager.restoreFromServer(hookState, sessionId);
                    }
                }
            } catch (err) {
                console.error('Failed to fetch hook state:', err);
            }

            // Fetch persisted plan and documents for this session
            if (window.hookManager) {
                window.hookManager.fetchPlan(sessionId);
                window.hookManager.fetchSessionDocs(sessionId);
            }
        };

        ws.onmessage = async (event) => {
            let data = event.data;

            // Decrypt if tunnel encryption is active
            if (typeof data === 'string' && data.includes('"_encrypted":true')) {
                try {
                    const enc = JSON.parse(data);
                    if (enc._encrypted && window.app && window.app._tunnelCryptoKey) {
                        data = await window.app._decryptTunnelMessage(enc);
                    }
                } catch (e) {
                    // Not encrypted or decryption failed, use raw data
                }
            }

            const msg = JSON.parse(data);
            // Keepalive: server pings every 30s and evicts clients that don't
            // pong within 60s. Without this, an idle session client would be
            // dropped (and its stale terminal size would pin the PTY small).
            if (msg.type === 'ping') {
                try { ws.send(JSON.stringify({ type: 'pong' })); } catch (e) {}
                return;
            }
            if (msg.type === 'session_output' && msg.data) {
                this.dismissConnectingOverlay(sessionId);
                if (this.isCodexAppServerSession(sessionId)) {
                    return;
                }
                terminal.write(msg.data);
                // Pipe a copy to SV for live PTY streaming while we wait for the
                // (slower) JSONL assistant event to materialize.
                if (this.structuredViewActive.get(sessionId)) {
                    window.structuredView?.onPtyOutput?.(sessionId, msg.data);
                }
                // Sync terminal prompt line to mobile input (debounced)
                this._scheduleMobileInputSync(sessionId);
            } else if (msg.type === 'session_status') {
                if (msg.data.status === 'completed' || msg.data.status === 'error' || msg.data.status === 'stopped') {
                    this.dismissConnectingOverlay(sessionId);
                    this._switchingSessions.delete(sessionId);
                    if (!this.isCodexAppServerSession(sessionId)) {
                        terminal.writeln(`\r\n\x1b[33mSession ${msg.data.status}\x1b[0m`);
                    }
                    this.updateSessionStatus(sessionId, msg.data.status);
                }
            } else if (msg.type === 'codex_command_result') {
                this._handleCodexCommandResult(msg.data);
            } else if (msg.type === 'codex_state') {
                this._handleCodexState(sessionId, msg.data);
            } else if (msg.type === 'codex_transcript') {
                window.structuredView?.appendCodexTranscriptEvent?.(sessionId, msg.data);
            } else if (msg.type && msg.type.startsWith('hook_')) {
                // Route hook messages to HookManager
                if (window.hookManager) {
                    window.hookManager.handleMessage(msg);
                }
            } else if (msg.type === 'session_event' && msg.data) {
                // Route structured view events
                if (window.structuredView) {
                    window.structuredView.appendEvent(sessionId, msg.data);
                }
            } else if (msg.type === 'structured_view_source_changed') {
                window.structuredView?.handleSourceChange?.(sessionId, msg.data || {});
            } else if (msg.type === 'session_harness_switched' && msg.data) {
                this.handleHarnessSwitched(sessionId, msg.data);
            } else if (msg.type === 'session_switching') {
                this.setSessionSwitching(sessionId, !!msg.data?.active);
            } else if (msg.type === 'input_rejected') {
                this.handleInputRejected(sessionId, msg.data || {});
            }
        };

        ws.onerror = (error) => {
            console.error(`WebSocket error for session ${sessionId}:`, error);
            // Don't update status here — onerror always fires before onclose,
            // and onclose handles reconnection. Firing 'error' here would
            // trigger auto-close before reconnection has a chance.
        };

        ws.onclose = () => {
            console.log(`WebSocket closed for session: ${sessionId}`);
            const termData = this.terminals.get(sessionId);
            if (!termData) return;

            // If this was an intentional disconnect (terminal disposed), don't reconnect
            if (termData._intentionalDisconnect) return;

            termData.terminal.writeln('\r\n\x1b[33mConnection lost, reconnecting...\x1b[0m');
            this.updateSessionStatus(sessionId, 'disconnected');
            this._reconnect(sessionId);
        };

        // Handle terminal input (desktop only - mobile uses input bar)
        if (window.innerWidth > 768) {
            terminal.onData((data) => {
                // Block input when structured view is active — let SV textarea handle it
                if (this.structuredViewActive.get(sessionId)) return;
                if (this._handleCodexInterruptInput(sessionId, data)) return;
                if (this._handleCodexSlashInput(sessionId, data)) return;
                data = this._sanitizeTerminalClientInput(data);
                if (!data || this.inputBlocked(sessionId)) return;
                if (ws.readyState === WebSocket.OPEN) {
                    this._sendTerminalMessage(ws, sessionId, 'input', data);
                    this.clearScrollLock(termData);
                }
            });
        }

        // Handle resize
        terminal.onResize(({ cols, rows }) => {
            this._sendResize(termData, cols, rows);
        });

        // Desktop scroll system — mirrors the mobile approach.
        // Mobile: pointer-events:none on .xterm-screen + custom touch handler
        //         using terminal.scrollLines() at 60fps.
        // Desktop: overflow-y:hidden on .xterm-viewport + custom wheel handler
        //          using terminal.scrollLines().
        // By disabling native CSS scroll on the viewport, xterm.js can no
        // longer fight our scroll position through scrollTop adjustments after
        // write processing.  All scrolling is programmatic, giving us full
        // control — exactly like mobile.
        if (window.innerWidth > 768) {
            const viewportEl = terminal.element?.querySelector('.xterm-viewport');
            if (viewportEl) {
                viewportEl.style.overflowY = 'hidden';
            }

            termData._userScrolledUp = false;
            termData._scrollLockY = null;
            let _userInitiatedScroll = false;
            let _restoringScroll = false;
            let _wheelAccum = 0;

            // Wheel handler — converts wheel deltas to scrollLines() calls
            // (mirrors mobile's touchmove → scrollLines() pattern)
            termData.container.addEventListener('wheel', (e) => {
                e.preventDefault();
                let pixelDelta = e.deltaY;
                if (e.deltaMode === 1) pixelDelta *= 17;       // line mode
                else if (e.deltaMode === 2) pixelDelta *= terminal.rows * 17; // page mode

                // Accumulate sub-line deltas for smooth trackpad scrolling
                if ((_wheelAccum > 0 && pixelDelta < 0) || (_wheelAccum < 0 && pixelDelta > 0)) {
                    _wheelAccum = 0; // direction changed
                }
                _wheelAccum += pixelDelta;
                const lineHeight = 17;
                const lines = Math.trunc(_wheelAccum / lineHeight);
                if (lines !== 0) {
                    _wheelAccum -= lines * lineHeight;
                    _userInitiatedScroll = true;
                    terminal.scrollLines(lines);
                    _userInitiatedScroll = false; // safety: clear in case onScroll didn't fire
                }
            }, { passive: false });

            // Custom key handler: scroll, copy/paste (Windows/Linux fix)
            terminal.attachCustomKeyEventHandler((domEvent) => {
                // Scroll: Shift+PgUp/PgDn
                if (domEvent.type === 'keydown' && domEvent.shiftKey &&
                    (domEvent.key === 'PageUp' || domEvent.key === 'PageDown')) {
                    _userInitiatedScroll = true;
                    requestAnimationFrame(() => { _userInitiatedScroll = false; });
                }

                // Copy: Ctrl+C with selection → copy instead of interrupt (fixes Windows)
                if (domEvent.type === 'keydown' && domEvent.ctrlKey && !domEvent.shiftKey &&
                    domEvent.key === 'c' && terminal.hasSelection()) {
                    navigator.clipboard.writeText(terminal.getSelection());
                    terminal.clearSelection();
                    return false; // prevent xterm from sending \x03
                }

                // Copy: Ctrl+Shift+C always copies (Linux terminal convention)
                if (domEvent.type === 'keydown' && domEvent.ctrlKey && domEvent.shiftKey &&
                    domEvent.key === 'C') {
                    if (terminal.hasSelection()) {
                        navigator.clipboard.writeText(terminal.getSelection());
                        terminal.clearSelection();
                    }
                    return false;
                }

                // Paste: Ctrl+Shift+V (Linux terminal convention)
                if (domEvent.type === 'keydown' && domEvent.ctrlKey && domEvent.shiftKey &&
                    domEvent.key === 'V') {
                    if (window.terminalManager?.structuredViewActive.get(sessionId)) {
                        return false; // let SV textarea handle paste
                    }
                    navigator.clipboard.readText().then(text => {
                        if (text && window.terminalManager) {
                            window.terminalManager.paste(text);
                        }
                    });
                    return false;
                }

                // Ctrl+Home / Ctrl+End jump the app's own viewport (Claude Code
                // scroll-to-top/bottom). The full alt-buffer redraw that follows
                // is sometimes not repainted by the DOM renderer until the next
                // scroll, leaving the screen blank — force a repaint. (Let xterm
                // still send the key by returning true.)
                if (domEvent.type === 'keydown' && domEvent.ctrlKey &&
                    (domEvent.key === 'Home' || domEvent.key === 'End')) {
                    this._refreshSoon(termData);
                }

                return true;
            });

            // Central scroll state manager — fires on every viewportY change.
            // Distinguishes user scroll (wheel/keyboard) from programmatic
            // scroll (xterm.js cursor-follow after write).
            terminal.onScroll(() => {
                if (_restoringScroll) return;

                const buf = terminal.buffer.active;

                if (_userInitiatedScroll) {
                    // User-initiated scroll — update lock state
                    _userInitiatedScroll = false;
                    if (buf.viewportY >= buf.baseY) {
                        this.clearScrollLock(termData);
                    } else {
                        termData._userScrolledUp = true;
                        termData._scrollLockY = buf.viewportY;
                    }
                    return;
                }

                // Programmatic scroll (xterm.js auto-follow after write)
                if (!termData._userScrolledUp) return;
                if (termData._scrollLockY == null) return;

                // Buffer reset (TUI full redraw shrinks baseY) — release lock
                if (termData._scrollLockY > buf.baseY) {
                    this.clearScrollLock(termData);
                    return;
                }

                // Restore the user's scroll position
                if (buf.viewportY !== termData._scrollLockY) {
                    _restoringScroll = true;
                    terminal.scrollLines(termData._scrollLockY - buf.viewportY);
                    _restoringScroll = false;
                }
            });
        } else {
            // Mobile — state tracked by touch handler, no onScroll guard needed
            termData._userScrolledUp = false;
            termData._scrollLockY = null;
        }
    }

    // Reconnect a terminal WebSocket after a connection drop.
    // Uses exponential backoff (1s, 2s, 4s, 8s, max 8s) up to 10 attempts.
    _reconnect(sessionId) {
        const termData = this.terminals.get(sessionId);
        if (!termData || termData._intentionalDisconnect) return;

        const maxAttempts = 10;
        const attempt = (termData._reconnectAttempt || 0) + 1;
        termData._reconnectAttempt = attempt;

        if (attempt > maxAttempts) {
            termData.terminal.writeln('\r\n\x1b[31mFailed to reconnect after multiple attempts.\x1b[0m');
            this.updateSessionStatus(sessionId, 'error');
            return;
        }

        const delay = Math.min(1000 * Math.pow(2, attempt - 1), 8000);
        console.log(`Reconnecting session ${sessionId} (attempt ${attempt}/${maxAttempts}) in ${delay}ms`);

        termData._reconnectTimer = setTimeout(() => {
            // Check again — session may have been closed by user during the wait
            const td = this.terminals.get(sessionId);
            if (!td || td._intentionalDisconnect) return;

            const protocol = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
            const ws = new WebSocket(`${protocol}//${window.location.host}/ws/session/${sessionId}`);
            // The server repeats the state to whoever connects during a switch.
            this._switchingSessions.delete(sessionId);

            ws.onopen = async () => {
	                console.log(`Reconnected WebSocket for session: ${sessionId}`);
	                td.ws = ws;
	                td._reconnectAttempt = 0;
	                if (!this.isCodexAppServerSession(sessionId)) {
	                    td.terminal.writeln('\r\n\x1b[32mReconnected\x1b[0m');
	                }
	                ws.send(JSON.stringify({ type: 'subscribe', channel: `session:${sessionId}` }));
	                this._sendResize(td, td.terminal.cols, td.terminal.rows, true);
	                this.updateSessionStatus(sessionId, 'running');
	                this.refreshCodexState(sessionId);
	                if (this.isCodexAppServerSession(sessionId)) {
	                    await this.refreshCodexTranscript(sessionId);
	                }
	            };

            ws.onmessage = async (event) => {
                let data = event.data;
                if (typeof data === 'string' && data.includes('"_encrypted":true')) {
                    try {
                        const enc = JSON.parse(data);
                        if (enc._encrypted && window.app && window.app._tunnelCryptoKey) {
                            data = await window.app._decryptTunnelMessage(enc);
                        }
                    } catch (e) {}
                }
                const msg = JSON.parse(data);
                if (msg.type === 'ping') {
                    try { ws.send(JSON.stringify({ type: 'pong' })); } catch (e) {}
                    return;
                }
                if (msg.type === 'session_output' && msg.data) {
                    if (this.isCodexAppServerSession(sessionId)) {
                        return;
                    }
                    td.terminal.write(msg.data);
                    if (this.structuredViewActive.get(sessionId)) {
                        window.structuredView?.onPtyOutput?.(sessionId, msg.data);
                    }
                } else if (msg.type === 'session_status') {
                    if (msg.data.status === 'completed' || msg.data.status === 'error' || msg.data.status === 'stopped') {
                        this._switchingSessions.delete(sessionId);
                        if (!this.isCodexAppServerSession(sessionId)) {
                            td.terminal.writeln(`\r\n\x1b[33mSession ${msg.data.status}\x1b[0m`);
                        }
                        this.updateSessionStatus(sessionId, msg.data.status);
                    }
                } else if (msg.type === 'codex_command_result') {
                    this._handleCodexCommandResult(msg.data);
                } else if (msg.type === 'codex_state') {
                    this._handleCodexState(sessionId, msg.data);
                } else if (msg.type === 'codex_transcript') {
                    window.structuredView?.appendCodexTranscriptEvent?.(sessionId, msg.data);
                } else if (msg.type === 'session_harness_switched' && msg.data) {
                    this.handleHarnessSwitched(sessionId, msg.data);
                } else if (msg.type === 'session_switching') {
                    this.setSessionSwitching(sessionId, !!msg.data?.active);
                } else if (msg.type === 'input_rejected') {
                    this.handleInputRejected(sessionId, msg.data || {});
                } else if (msg.type && msg.type.startsWith('hook_')) {
                    if (window.hookManager) {
                        window.hookManager.handleMessage(msg);
                    }
                } else if (msg.type === 'session_event' && msg.data) {
                    if (window.structuredView) {
                        window.structuredView.appendEvent(sessionId, msg.data);
                    }
                } else if (msg.type === 'structured_view_source_changed') {
                    window.structuredView?.handleSourceChange?.(sessionId, msg.data || {});
                }
            };

            ws.onerror = (error) => {
                console.error(`WebSocket reconnect error for session ${sessionId}:`, error);
            };

            ws.onclose = () => {
                const td2 = this.terminals.get(sessionId);
                if (!td2 || td2._intentionalDisconnect) return;
                console.log(`WebSocket closed again for session ${sessionId}, retrying...`);
                this._reconnect(sessionId);
            };

            // Re-bind terminal input to new WebSocket
            if (window.innerWidth > 768) {
                td.terminal.onData((data) => {
                    // Block input when structured view is active
                    if (this.structuredViewActive.get(sessionId)) return;
                    if (this._handleCodexInterruptInput(sessionId, data)) return;
                    if (this._handleCodexSlashInput(sessionId, data)) return;
                    data = this._sanitizeTerminalClientInput(data);
                    if (!data || this.inputBlocked(sessionId)) return;
                    if (ws.readyState === WebSocket.OPEN) {
                        this._sendTerminalMessage(ws, sessionId, 'input', data);
                        this.clearScrollLock(td);
                    }
                });
            }

            td.terminal.onResize(({ cols, rows }) => {
                this._sendResize(td, cols, rows);
            });
        }, delay);
    }

    // Clear scroll lock state — resumes auto-scroll to bottom.
    clearScrollLock(termData) {
        termData._userScrolledUp = false;
        termData._scrollLockY = null;
    }

    // Update session status and notify UI
    updateSessionStatus(sessionId, status) {
        const termData = this.terminals.get(sessionId);
        if (termData) {
            termData.status = status;
            if (this.isCodexAppServerSession(sessionId)) {
                const current = this._codexState.get(sessionId) || this._codexDefaultState(sessionId);
                if (status === 'disconnected' || status === 'error' || status === 'stopped' || status === 'completed') {
                    this._codexState.set(sessionId, {
                        ...current,
                        phase: status === 'error' ? 'error' : status,
                        detail: status === 'disconnected' ? 'Connection lost' : `Session ${status}`,
                        activeTurn: false,
                        activeProcessCount: 0,
                        activeCommandProcesses: []
                    });
                    window.structuredView?.updateCodexState?.(sessionId, this._codexState.get(sessionId));
                }
            }

            // Dispatch custom event for UI to update
            window.dispatchEvent(new CustomEvent('session-status-changed', {
                detail: { sessionId, status }
            }));
        }
    }

    getSessionStatus(sessionId) {
        const termData = this.terminals.get(sessionId);
        return termData ? termData.status : 'unknown';
    }

    // Switch active terminal display
    switchToSession(sessionId) {
        if (!this.terminals.has(sessionId)) {
            console.warn(`Session ${sessionId} not found in terminals map`);
            return;
        }

        console.log(`Switching to session: ${sessionId}`);

        // Hide all terminals and structured views
        this.terminals.forEach((termData, sid) => {
            termData.container.classList.remove('active');
        });
        if (window.structuredView) {
            window.structuredView.views.forEach((view, sid) => {
                view.container.classList.remove('active');
            });
        }

        this.activeSessionId = sessionId;
        const isCodexAppServer = this.isCodexAppServerSession(sessionId);
        if (isCodexAppServer) {
            this.structuredViewActive.set(sessionId, true);
        }

        // Check if structured view is active for this session
        if (this.structuredViewActive.get(sessionId) && window.structuredView) {
            if (isCodexAppServer) {
                window.structuredView.showCodex?.(sessionId);
            } else {
                window.structuredView.show(sessionId);
            }
            this._updateStructuredViewButton(true);
        } else {
            // Show terminal
            const termData = this.terminals.get(sessionId);
            termData.container.classList.add('active');
            this._updateStructuredViewButton(false);

            // Re-fit terminal after layout settles (double rAF ensures paint is done)
            requestAnimationFrame(() => {
                requestAnimationFrame(() => {
                    this.safeFit(termData);
                    this.clearScrollLock(termData);
                    termData.terminal.scrollToBottom();
                    if (window.innerWidth > 768) {
                        termData.terminal.focus();
                    }
                });
            });
        }
        this._syncCodexAgentChrome();

        // Notify hook manager to refresh panel/badge for the new session
        if (window.hookManager) {
            window.hookManager.onSessionSwitch();
        }
    }

    // Toggle between terminal and structured view for the active session
    toggleStructuredView() {
        const sessionId = this.activeSessionId;
        if (!sessionId || !window.structuredView) return;

        if (this.isCodexAppServerSession(sessionId)) {
            this.structuredViewActive.set(sessionId, true);
            const termData = this.terminals.get(sessionId);
            termData?.container?.classList.remove('active');
            termData?.terminal?.blur?.();
            window.structuredView.showCodex?.(sessionId);
            this._updateStructuredViewButton(true);
            this._syncCodexAgentChrome();
            return;
        }

        const isActive = this.structuredViewActive.get(sessionId) || false;
        const isMobile = window.innerWidth <= 768;
        flog('SV-TOGGLE', `toggleStructuredView: sessionId=${sessionId}, currentlyActive=${isActive}, isMobile=${isMobile}`);

        if (isActive) {
            // Switch back to terminal — sync textarea to terminal prompt
            const termData = this.terminals.get(sessionId);
            const wsOpen = termData?.ws?.readyState === WebSocket.OPEN;

            if (isMobile) {
                const mobileInput = document.getElementById('mobile-terminal-input');
                const svText = mobileInput?.value ?? '';
                const svOriginal = this._svOriginalValue ?? '';
                flog('SV-TOGGLE', `SV->Terminal (mobile): svText="${svText}" (len=${svText.length}), svOriginal="${svOriginal}" (len=${svOriginal.length}), wsOpen=${wsOpen}`);

                if (svText !== svOriginal && wsOpen && !this.inputBlocked(sessionId)) {
                    flog('SV-TOGGLE', `SV->Terminal (mobile): text changed, atomic replaceTerminalLine`);
                    this.suppressMobileSync(800);
                    this.replaceTerminalLine(sessionId, svText, svOriginal.length);
                } else {
                    flog('SV-TOGGLE', `SV->Terminal (mobile): no change or ws closed, skipping sync`);
                }
            } else {
                const svView = window.structuredView.views.get(sessionId);
                const svText = svView?.textarea?.value ?? '';
                const svOriginal = svView?._originalValue ?? '';
                flog('SV-TOGGLE', `SV->Terminal (desktop): svText="${svText}" (len=${svText.length}), svOriginal="${svOriginal}" (len=${svOriginal.length}), wsOpen=${wsOpen}`);

                if (svText !== svOriginal && wsOpen && !this.inputBlocked(sessionId)) {
                    flog('SV-TOGGLE', `SV->Terminal (desktop): text changed, atomic replaceTerminalLine`);
                    this.suppressMobileSync(800);
                    this.replaceTerminalLine(sessionId, svText, svOriginal.length);
                } else {
                    flog('SV-TOGGLE', `SV->Terminal (desktop): no change or ws closed, skipping sync`);
                }
            }

            this.structuredViewActive.set(sessionId, false);
            window.structuredView.hide(sessionId);

            if (termData) {
                termData.container.classList.add('active');
                requestAnimationFrame(() => {
                    requestAnimationFrame(() => {
                        this.safeFit(termData);
                        termData.terminal.scrollToBottom();
                        if (window.innerWidth > 768) {
                            termData.terminal.focus();
                        }
                    });
                });
            }
            this._updateStructuredViewButton(false);
            flog('SV-TOGGLE', `SV->Terminal: done, structuredViewActive=false`);
        } else {
            // Switch to structured view
            this.structuredViewActive.set(sessionId, true);

            const termData = this.terminals.get(sessionId);
            if (termData) {
                termData.container.classList.remove('active');
                // Blur terminal so keyboard/paste events go to SV textarea, not xterm.js
                termData.terminal.blur();
            }

            window.structuredView.show(sessionId);
            this._updateStructuredViewButton(true);

            // Populate textarea from _knownInput (trusted), fallback to buffer read if never tracked
            const knownRaw = this._knownInput.get(sessionId);
            const bufValue = this.getSessionLineContent(sessionId);
            // If _knownInput has been set (even to ''), trust it. Otherwise fall back to buffer.
            const value = (knownRaw !== undefined) ? knownRaw : bufValue;
            flog('SV-TOGGLE', `Terminal->SV: knownInput=${knownRaw !== undefined ? `"${knownRaw}" (len=${knownRaw.length})` : 'undefined'}, bufRead="${bufValue}" (len=${bufValue.length}), value="${value}" (len=${value.length}), isMobile=${isMobile}`);

            if (isMobile) {
                const mobileInput = document.getElementById('mobile-terminal-input');
                if (mobileInput) {
                    const oldValue = mobileInput.value;
                    mobileInput.value = value;
                    mobileInput._lastSyncedValue = value;
                    this._svOriginalValue = value;
                    flog('SV-TOGGLE', `Terminal->SV (mobile): old="${oldValue}" (len=${oldValue.length}), new="${value}" (len=${value.length})`);
                }
            } else {
                const svView = window.structuredView.views.get(sessionId);
                if (svView?.textarea) {
                    const oldValue = svView.textarea.value;
                    svView.textarea.value = value;
                    svView._originalValue = value;
                    svView.textarea.style.height = 'auto';
                    svView.textarea.style.height = Math.min(svView.textarea.scrollHeight, 150) + 'px';
                    flog('SV-TOGGLE', `Terminal->SV (desktop): old="${oldValue}" (len=${oldValue.length}), new="${value}" (len=${value.length})`);
                    requestAnimationFrame(() => svView.textarea.focus());
                }
            }
            flog('SV-TOGGLE', `Terminal->SV: done, structuredViewActive=true`);
        }

        // Persist preference
        try {
            const prefs = JSON.parse(localStorage.getItem('sv_prefs') || '{}');
            prefs[sessionId] = this.structuredViewActive.get(sessionId);
            localStorage.setItem('sv_prefs', JSON.stringify(prefs));
        } catch (e) { /* ignore */ }
    }

    // Update the toggle button visual state
    _updateStructuredViewButton(active) {
        const btn = document.getElementById('btn-structured-view');
        if (btn) {
            btn.classList.toggle('active', active);
        }
    }

    // Close a terminal session
    disconnect(sessionId) {
        const termData = this.terminals.get(sessionId);
        if (!termData) {
            console.warn(`Session ${sessionId} not found for disconnect`);
            return;
        }

        console.log(`Disconnecting session: ${sessionId}`);

        // Mark as intentional so reconnect logic doesn't fire
        termData._intentionalDisconnect = true;

        // Cancel any pending reconnect timer
        if (termData._reconnectTimer) {
            clearTimeout(termData._reconnectTimer);
        }

        // Remove resize observer
        if (termData.resizeObserver) {
            termData.resizeObserver.disconnect();
        }

        // Close WebSocket
        if (termData.ws) {
            termData.ws.onmessage = null; // Prevent writes to disposed terminal
            termData.ws.onerror = null;
            termData.ws.onclose = null;
            termData.ws.close();
        }

        // Dispose terminal
        if (termData.terminal) {
            termData.terminal.dispose();
        }

        // Remove container from DOM
        if (termData.container) {
            termData.container.remove();
        }

        // Clean up structured view
        if (window.structuredView) {
            window.structuredView.dispose(sessionId);
        }
        this.structuredViewActive.delete(sessionId);
        this._codexTranscriptLoaded.delete(sessionId);
        this._codexTranscriptLoading.delete(sessionId);
        const transcriptRetryTimer = this._codexTranscriptRetryTimers.get(sessionId);
        if (transcriptRetryTimer) {
            clearTimeout(transcriptRetryTimer);
        }
        this._codexTranscriptRetryTimers.delete(sessionId);

        // Remove from map
        this.terminals.delete(sessionId);
        this._switchingSessions.delete(sessionId);

        // If this was active, switch to another tab
        if (this.activeSessionId === sessionId) {
            const remainingSessions = Array.from(this.terminals.keys());
            if (remainingSessions.length > 0) {
                this.switchToSession(remainingSessions[0]);
            } else {
                this.activeSessionId = null;
            }
        }
    }

    // Rename a session tab
    renameSession(sessionId, newName) {
        const termData = this.terminals.get(sessionId);
        if (termData) {
            termData.sessionName = newName;
        }
    }

    // Get session name
    getSessionName(sessionId) {
        const termData = this.terminals.get(sessionId);
        return termData ? termData.sessionName : null;
    }

    // Check if session is open in a tab
    hasSession(sessionId) {
        return this.terminals.has(sessionId);
    }

    // Get all open session IDs
    getOpenSessions() {
        return Array.from(this.terminals.keys());
    }

    // Get active session ID
    getActiveSessionId() {
        return this.activeSessionId;
    }

    // Scroll a terminal by `lines` (>0 = toward newest, <0 = toward oldest).
    //
    // When the app (Claude Code 2.1.x) has mouse tracking active, it owns the
    // viewport and there is no xterm scrollback to move — so we forward the
    // scroll intent as SGR mouse-wheel events (btn 64 = up, 65 = down) to the
    // PTY and let the app scroll its own transcript. Desktop wheel is forwarded
    // natively by xterm.js, but touch is not, so this is what makes mobile
    // scrolling work again. Otherwise (plain shell / normal buffer) we scroll
    // xterm's scrollback directly.
    _scrollTerminal(termData, lines) {
        if (!termData?.terminal || !lines) return;
        const t = termData.terminal;
        const mouseOn = t.modes && t.modes.mouseTrackingMode && t.modes.mouseTrackingMode !== 'none';
        if (mouseOn) {
            const btn = lines > 0 ? 65 : 64; // 65 = wheel down, 64 = wheel up
            const count = Math.min(Math.abs(lines), 5);
            const col = Math.max(1, Math.min(t.cols, Math.ceil(t.cols / 2)));
            const row = Math.max(1, Math.min(t.rows, Math.ceil(t.rows / 2)));
            let seq = '';
            for (let i = 0; i < count; i++) seq += `\x1b[<${btn};${col};${row}M`;
            if (termData.ws && termData.ws.readyState === WebSocket.OPEN) {
                termData.ws.send(JSON.stringify({ type: 'input', data: seq }));
            }
        } else {
            t.scrollLines(lines);
        }
    }

    // Jump to the top/bottom of a terminal. When the app owns the viewport
    // (mouse tracking on, e.g. Claude Code 2.1.x), there is no xterm scrollback
    // to jump within — so send the app's own scroll shortcut: Ctrl+End jumps to
    // the bottom (`ESC[1;5F`), Ctrl+Home to the top (`ESC[1;5H`). These are the
    // exact sequences xterm.js emits for those keys. Otherwise (plain shell /
    // normal buffer) scroll xterm's scrollback directly.
    _jumpScroll(termData, toBottom) {
        if (!termData?.terminal) return;
        const t = termData.terminal;
        const mouseOn = t.modes && t.modes.mouseTrackingMode && t.modes.mouseTrackingMode !== 'none';
        if (mouseOn) {
            const seq = toBottom ? '\x1b[1;5F' : '\x1b[1;5H'; // Ctrl+End / Ctrl+Home
            if (termData.ws && termData.ws.readyState === WebSocket.OPEN) {
                termData.ws.send(JSON.stringify({ type: 'input', data: seq }));
            }
            this._refreshSoon(termData);
        } else if (toBottom) {
            t.scrollToBottom();
        } else {
            t.scrollToTop();
        }
    }

    // Force the DOM renderer to repaint a few times over the next ~350ms. After
    // the app (Claude Code) redraws the alt buffer in response to a jump/scroll,
    // the renderer occasionally leaves the screen blank until the next scroll;
    // these refreshes catch the redraw (local fast, remote SSH slower).
    _refreshSoon(termData) {
        const t = termData?.terminal;
        if (!t) return;
        const refresh = () => { try { t.refresh(0, t.rows - 1); } catch (e) {} };
        for (const d of [50, 150, 350]) setTimeout(refresh, d);
    }

    _sendResize(termData, cols, rows, force = false) {
        if (!termData?.ws || termData.ws.readyState !== WebSocket.OPEN) return;
        if (!this._shouldOwnResize(termData)) {
            this._releaseResize(termData);
            return;
        }
        if (termData._resizeReleased) force = true;
        cols = Math.max(1, Math.floor(cols || 0));
        rows = Math.max(1, Math.floor(rows || 0));
        const key = `${cols}x${rows}`;
        if (!force && termData._lastResizeSent === key) return;
        termData._lastResizeSent = key;
        termData._resizeReleased = false;
        termData.ws.send(JSON.stringify({ type: 'resize', data: { cols, rows } }));
    }

    _shouldOwnResize(termData) {
        if (!termData) return false;
        if (document.hidden) return false;
        if (window.app?.currentView && window.app.currentView !== 'terminal') return false;
        return this.activeSessionId === termData.sessionId && termData.container?.classList.contains('active');
    }

    _releaseResize(termData) {
        if (!termData?.ws || termData.ws.readyState !== WebSocket.OPEN) return;
        if (termData._resizeReleased) return;
        termData._resizeReleased = true;
        termData.ws.send(JSON.stringify({ type: 'resize_release' }));
    }

    releaseAllResize() {
        this.terminals.forEach((termData) => this._releaseResize(termData));
    }

    resumeActiveResize() {
        const termData = this.activeSessionId ? this.terminals.get(this.activeSessionId) : null;
        if (termData?.terminal) {
            this._sendResize(termData, termData.terminal.cols, termData.terminal.rows, true);
        }
    }

    // Write to active terminal
    write(data) {
        if (this.activeSessionId) {
            const termData = this.terminals.get(this.activeSessionId);
            if (termData && termData.terminal) {
                termData.terminal.write(data);
            }
        }
    }

    // Sync the xterm viewport's scroll area height with the actual buffer state.
    // After repeated fit/resize operations, the .xterm-scroll-area height can
    // drift from the real content height, preventing wheel scrolling from
    // reaching the bottom even though scrollToBottom() (xterm.js internal) works.
    syncViewport(termData) {
        if (!termData?.terminal?.element) return;
        const term = termData.terminal;
        const viewportEl = term.element.querySelector('.xterm-viewport');
        const scrollArea = term.element.querySelector('.xterm-scroll-area');
        if (!viewportEl || !scrollArea) return;

        const buf = term.buffer.active;
        if (buf.baseY === 0) return; // Nothing in scrollback

        // Cell height = visible viewport height / visible rows
        const cellHeight = viewportEl.offsetHeight / term.rows;
        const expectedHeight = Math.ceil((buf.baseY + term.rows) * cellHeight);
        const currentHeight = parseInt(scrollArea.style.height, 10) || 0;

        // Only fix if there's a meaningful drift (> 1 line)
        if (Math.abs(expectedHeight - currentHeight) > cellHeight) {
            scrollArea.style.height = expectedHeight + 'px';
        }
    }

    // Fit the terminal to its container, applying a safety margin on mobile.
    // On mobile browsers, sub-pixel font rendering can cause fitAddon to
    // calculate 1-2 more columns than actually fit visually. When the PTY
    // has more cols than the rendered terminal, TUI redraws (ANSI escapes)
    // wrap at the wrong position, causing garbled/duplicated lines.
    //
    // Each term.resize() also triggers a PTY SIGWINCH, which makes the
    // Claude Code TUI redraw the task list / status bar without emitting
    // clear-to-EOL. Sub-cell rows oscillations (e.g. scrollbar appearing,
    // 1px height shift from a panel) would otherwise accumulate visual
    // garbage over the session. The alternate buffer has no scrollback,
    // and remote PTYs (especially Windows ConPTY over SSH) take longer
    // to redraw cleanly after a window-change, so we apply progressively
    // stricter thresholds.
    safeFit(termData) {
        if (!termData || !termData.fitAddon || !termData.terminal) return;
        const term = termData.terminal;
        const buf = term.buffer.active;
        const isAlt = buf.type === 'alternate';
        const isRemote = !!termData.isRemote;
        const wasAtBottom = buf.viewportY >= buf.baseY;
        const prevViewportY = buf.viewportY;

        const proposed = termData.fitAddon.proposeDimensions();
        if (!proposed) return;

        let cols = proposed.cols;
        let rows = proposed.rows;
        if (window.innerWidth <= 768) {
            cols = Math.max(20, cols - 1);
        }

        const colsDelta = Math.abs(cols - term.cols);
        const rowsDelta = Math.abs(rows - term.rows);
        let minRowsDelta = 2;
        if (isRemote && isAlt) minRowsDelta = 8;
        else if (isRemote || isAlt) minRowsDelta = 4;
        if (colsDelta === 0 && rowsDelta < minRowsDelta) return;

        // Use fit() rather than term.resize() so the render service is
        // cleared before the resize — otherwise stale glyphs from the
        // previous geometry can survive on the canvas, very visible in
        // alternate buffer mode where there is no scrollback to mask it.
        termData.fitAddon.fit();
        if (window.innerWidth <= 768) {
            const safeCols = Math.max(20, term.cols - 1);
            if (safeCols !== term.cols) term.resize(safeCols, term.rows);
        }

        // The render service clear above is not enough on its own: xterm's
        // glyph texture atlas can still hold cached glyphs at positions
        // that no longer match the new geometry, producing visually wrong
        // characters in buffer cells that are themselves correct (e.g.
        // "Conversa Portal" rendered as "Cousulta Postal"). Drop the atlas
        // and force a full viewport repaint so the canvas re-tracks the
        // buffer.
        if (typeof term.clearTextureAtlas === 'function') {
            term.clearTextureAtlas();
        }
        term.refresh(0, term.rows - 1);

        this.syncViewport(termData);

        if (wasAtBottom) {
            term.scrollToBottom();
        } else {
            const targetY = Math.min(prevViewportY, buf.baseY);
            if (buf.viewportY !== targetY) {
                term.scrollLines(targetY - buf.viewportY);
            }
            if (termData._userScrolledUp) {
                termData._scrollLockY = buf.viewportY;
            }
        }
    }

    // Re-fit the active terminal to ensure cols/rows match the container.
    // Call this before sending navigation keys on mobile to prevent
    // rendering glitches from column mismatch between xterm.js and PTY.
    ensureFit() {
        if (this.activeSessionId) {
            const termData = this.terminals.get(this.activeSessionId);
            if (termData) {
                this.safeFit(termData);
            }
        }
    }

    // A session served by a structured runner (Codex app-server or
    // Antigravity over ACP): the terminal and the structured view speak the
    // codex_command protocol to it.
    isCodexAppServerSession(sessionId) {
        if (this.isAntigravityACPSession(sessionId)) return true;
        const termData = this.terminals.get(sessionId);
        if (!termData || termData.backend !== 'codex') return false;
        const runtime = String(termData.codexRuntime || '').trim().toLowerCase().replace(/_/g, '-');
        return runtime === 'app-server' || runtime === 'appserver';
    }

    // Antigravity runs only over ACP; a session recorded with the removed
    // antigravity/cli harness is restored over ACP as well.
    isAntigravityACPSession(sessionId) {
        const termData = this.terminals.get(sessionId);
        return !!termData && termData.backend === 'antigravity';
    }

    async handleHarnessSwitched(sessionId, data) {
        const to = data?.to || {};
        const targetBackend = to.backend || '';
        const dedupKey = `${sessionId}|${targetBackend}|${to.harness || ''}|${to.model || ''}|${data?.from?.segment_id || ''}`;
        const now = Date.now();
        if (!this._lastHarnessSwitch) this._lastHarnessSwitch = new Map();
        const prev = this._lastHarnessSwitch.get(sessionId);
        if (prev && prev.key === dedupKey && (now - prev.ts) < 2000) {
            return;
        }
        this._lastHarnessSwitch.set(sessionId, { key: dedupKey, ts: now });

        // The new agent's prompt is empty: nothing typed so far is in it.
        this._knownInput.delete(sessionId);
        // Keep operation IDs for delayed refusals, but never replay the old
        // prompt into the new agent's synchronization state.
        for (const op of this._sentInput.get(sessionId) || []) op.replaced = true;
        const mobileInput = document.getElementById('mobile-terminal-input');
        if (mobileInput?._draft?.sessionId === sessionId) mobileInput._draft = null;
        if (mobileInput && sessionId === this.activeSessionId) mobileInput._lastSyncedValue = '';

        const termData = this.terminals.get(sessionId);
        if (termData && targetBackend) {
            termData.backend = targetBackend;
            termData.harness = to.harness || targetBackend;
            if (targetBackend === 'codex') {
                termData.codexRuntime = to.harness === 'codex/tui' ? 'tui' : 'app-server';
            } else {
                termData.codexRuntime = '';
            }
        }
        this._codexTranscriptLoaded.delete(sessionId);
        const isStructuredTarget = this.isCodexAppServerSession(sessionId);
        if (isStructuredTarget && window.structuredView) {
            this.structuredViewActive.set(sessionId, true);
            this._codexState.set(sessionId, this._codexDefaultState(sessionId));
            await window.structuredView.loadPriorSegments?.(sessionId);
            if (this.activeSessionId === sessionId) {
                termData?.container?.classList.remove('active');
                window.structuredView.showCodex?.(sessionId);
                this._updateStructuredViewButton(true);
            }
            this.refreshCodexState?.(sessionId);
            await this.refreshCodexTranscript?.(sessionId, { force: true });
        } else if (window.structuredView) {
            this._codexState.delete(sessionId);
            const view = window.structuredView.views.get(sessionId);
            if (view) {
                view.loaded = false;
                view.codexMode = false;
                view.codexState = null;
                view.priorSegmentEvents = [];
                window.structuredView._configureCodexView?.(view, false);
            }
            if (this.activeSessionId === sessionId && this.structuredViewActive.get(sessionId)) {
                window.structuredView.show(sessionId);
                this._updateStructuredViewButton(true);
            }
        }
        this._syncCodexAgentChrome?.();
        window.app?.loadSessions?.();
    }

    _handleCodexSlashInput(sessionId, data) {
        if (!this.codexSlashPalette) return false;
        return this.codexSlashPalette.handleData(sessionId, data);
    }

    requestCodexCommand(sessionId, action, params = {}) {
        const termData = this.terminals.get(sessionId);
        if (!termData?.ws || termData.ws.readyState !== WebSocket.OPEN) {
            return Promise.reject(new Error('Session WebSocket is not connected'));
        }
        const id = `codex-${Date.now()}-${this._codexCommandSeq++}`;
        return new Promise((resolve, reject) => {
            const timer = setTimeout(() => {
                this._codexCommandPending.delete(id);
                reject(new Error('Codex command timed out'));
            }, 25000);
            this._codexCommandPending.set(id, { resolve, reject, timer });
            termData.ws.send(JSON.stringify({
                type: 'codex_command',
                data: { id, action, params }
            }));
        });
    }

    _handleCodexCommandResult(data) {
        if (!data?.id) return;
        const pending = this._codexCommandPending.get(data.id);
        if (!pending) return;
        clearTimeout(pending.timer);
        this._codexCommandPending.delete(data.id);
        if (data.ok) {
            pending.resolve(data.result);
        } else {
            pending.reject(new Error(data.error || 'Codex command failed'));
        }
    }

    // ---- Input while the session switches harnesses ----
    // The server refuses input during a switch. Every sender below returns
    // whether the text went out, and whoever holds the text keeps it if not.

    setSessionSwitching(sessionId, active) {
        const was = this._switchingSessions.has(sessionId);
        if (active) this._switchingSessions.add(sessionId);
        else this._switchingSessions.delete(sessionId);
        const input = document.getElementById('mobile-terminal-input');
        if (was && !active && sessionId === this.activeSessionId && input && input.value !== (input._lastSyncedValue || '')) {
            // What was typed on the mobile bar meanwhile is still to be synced.
            input.dispatchEvent(new Event('input', { bubbles: true }));
        }
    }

    inputBlocked(sessionId) {
        if (!this._switchingSessions.has(sessionId)) return false;
        this._warnInput('Switching harness', 'Not sent: wait for the switch to finish. Your text was kept.');
        return true;
    }

    _warnInput(title, message) {
        const now = Date.now();
        if (now - (this._lastInputWarning || 0) < 4000) return;
        this._lastInputWarning = now;
        window.app?.showToast?.(title, message, 'warning');
    }

    // Puts text that did not reach the agent back where the user can resend it.
    keepUnsentInput(sessionId, text) {
        if (!text) return;
        const isMobile = window.innerWidth <= 768;
        const mobileInput = document.getElementById('mobile-terminal-input');
        const svTextarea = window.structuredView?.views?.get(sessionId)?.textarea;
        const mobileHere = isMobile && mobileInput && sessionId === this.activeSessionId;
        const field = mobileHere ? mobileInput : svTextarea;
        if (field) {
            if (field.value !== text) field.value = field.value ? `${text}\n${field.value}` : text;
            if (field === mobileInput) field._lastSyncedValue = '';
            if (field === mobileInput || this.structuredViewActive.get(sessionId)) return;
        }
        // The terminal has no field to put it back in.
        const box = document.createElement('div');
        box.className = 'confirm-modal-overlay unsent-input-overlay';
        box.innerHTML = `
            <div class="confirm-modal" role="dialog" aria-modal="true" aria-label="Text not sent">
                <div class="confirm-modal-title">Text not sent</div>
                <div class="confirm-modal-message">The session did not receive this text. Copy it and send it again.</div>
                <textarea class="form-input unsent-input-text" rows="4" readonly></textarea>
                <div class="confirm-modal-actions">
                    <button type="button" class="confirm-modal-cancel">Close</button>
                </div>
            </div>`;
        const area = box.querySelector('textarea');
        area.value = text;
        box.querySelector('button').addEventListener('click', () => box.remove());
        document.body.appendChild(box);
        area.select();
    }

    // The server refused something already sent (a switch began on the way).
    handleInputRejected(sessionId, data) {
        const text = data.text || '';
        const kind = data.kind || 'input';
        const ops = this._sentInput.get(sessionId) || [];
        const draft = data.id && ops.find(op => op.id === data.id)?.mobile;
        const typed = text.replace(/\x1b\[[0-9;?<>]*[A-Za-z~]/g, '');
        if (kind === 'input' && !typed) return; // scrolling and other sequences nobody typed
        this._warnInput('Text not sent', data.message || 'The session did not receive your text.');
        if (kind === 'submit_line' || kind === 'type_line') {
            window.structuredView?.removeOptimisticUserMessage?.(sessionId, text);
        }
        if (draft?.submitted) {
            // Several writes of a single submission can be rejected. Only
            // restore its text once, even if the next draft is already open.
            if (!draft.restored) this.keepUnsentInput(sessionId, draft.text);
            draft.restored = true;
        } else if (kind === 'submit_line' || kind === 'type_line') {
            this.keepUnsentInput(sessionId, text);
        }
        // Whatever comes back to the bar, only what the agent really has counts
        // as synced: sending again carries the rest, not just the Enter.
        this._forgetRefusedInput(sessionId, data);
    }

    // Send input to active terminal.
    // Blocks input if a session transition is in progress (pendingSessionOpen)
    // to prevent stray input from reaching the wrong session.
    sendInput(data) {
        if (window.app && window.app.pendingSessionOpen) {
            flog('TERM-INPUT', `sendInput BLOCKED: session transition in progress for ${window.app.pendingSessionOpen.sessionId}, data="${data.length > 20 ? data.substring(0,20)+'...' : data}"`);
            return;
        }
        if (this.activeSessionId) {
            // Block input to terminal when structured view is active — input should go to SV textarea
            if (this.structuredViewActive.get(this.activeSessionId)) {
                flog('TERM-INPUT', `sendInput BLOCKED: SV active for ${this.activeSessionId.slice(0,8)}, data="${data.length > 20 ? data.substring(0,20)+'...' : data}"`);
                return;
            }
            this.sendInputToSession(this.activeSessionId, data);
        }
    }

    // Send a complex edit (autocorrect): backend splits backspaces + text with a delay
    sendComplexEdit(sessionId, backspaces, text, mobile) {
        const termData = this.terminals.get(sessionId);
        const wsOpen = termData?.ws?.readyState === WebSocket.OPEN;
        text = this._sanitizeTerminalClientInput(text);
        flog('TERM-INPUT', `sendComplexEdit: sessionId=${sessionId}, backspaces=${backspaces}, text="${text}", wsOpen=${wsOpen}`);
        if (termData && termData.ws && wsOpen) {
            if (this.inputBlocked(sessionId)) return false;
            this._sendTerminalMessage(termData.ws, sessionId, 'complex_edit', text, backspaces, mobile);
            return true;
        }
        return false;
    }

    // Replace terminal input line: clear with backspaces then type new text, all server-side (atomic).
    // Uses _knownInput as primary source, cross-checks with buffer read and caller hint.
    // Extra backspaces on empty prompt are harmless.
    replaceTerminalLine(sessionId, newText, hintCharCount, mobile) {
        const knownLen = (this._knownInput.get(sessionId) ?? '').length;
        const bufferText = this.getSessionLineContent(sessionId);
        const bufLen = bufferText.length;
        const hintLen = (typeof hintCharCount === 'number' && hintCharCount > 0) ? hintCharCount : 0;
        const bsCount = Math.max(knownLen, bufLen, hintLen) * 2;
        flog('TERM-INPUT', `replaceTerminalLine: sessionId=${sessionId}, knownLen=${knownLen}, bufLen=${bufLen}, hintLen=${hintLen}, bsCount=${bsCount}, newText="${newText}" (len=${newText.length})`);
        if (bsCount > 0 || newText) {
            if (!this.sendComplexEdit(sessionId, bsCount, newText, mobile)) return false;
        }
        return true;
    }

    // Submit text to terminal: server bulk-writes text, sleeps, then writes \r.
    submitTerminalLine(sessionId, text, mobile) {
        text = this._sanitizeTerminalClientInput(text);
        flog('TERM-INPUT', `submitTerminalLine: sessionId=${sessionId}, text="${text}" (len=${text.length})`);
        const termData = this.terminals.get(sessionId);
        if (termData && termData.ws && termData.ws.readyState === WebSocket.OPEN) {
            if (this.inputBlocked(sessionId)) return false;
            this._sendTerminalMessage(termData.ws, sessionId, 'submit_line', text, 0, mobile);
            // Optimistic echo on SV — show the user card immediately instead of
            // waiting ~500ms+ for Claude Code to write the user line to JSONL.
            if (text && !this.isCodexAppServerSession(sessionId) && this.structuredViewActive.get(sessionId) && window.structuredView) {
                window.structuredView.addOptimisticUserMessage?.(sessionId, text);
            }
            return true;
        }
        flog('TERM-INPUT', `submitTerminalLine SKIPPED: no open WS`);
        this._warnInput('Not connected', 'Not sent: the session is not connected. Your text was kept.');
        return false;
    }

    // Type text char-by-char then submit: server writes each char with 1ms spacing
    // to avoid readline paste detection, then sends \r. Use for programmatic text
    // that wasn't user-typed (e.g. auto-generated image prompts).
    typeAndSubmitLine(sessionId, text) {
        text = this._sanitizeTerminalClientInput(text);
        flog('TERM-INPUT', `typeAndSubmitLine: sessionId=${sessionId}, text="${text}" (len=${text.length})`);
        const termData = this.terminals.get(sessionId);
        if (termData && termData.ws && termData.ws.readyState === WebSocket.OPEN) {
            if (this.inputBlocked(sessionId)) return false;
            this._sendTerminalMessage(termData.ws, sessionId, 'type_line', text);
            return true;
        }
        flog('TERM-INPUT', `typeAndSubmitLine SKIPPED: no open WS`);
        this._warnInput('Not connected', 'Not sent: the session is not connected. Your text was kept.');
        return false;
    }

    // Clear the terminal input line (no new text). Legacy wrapper.
    clearTerminalLine(sessionId, hintCharCount) {
        this.replaceTerminalLine(sessionId, '', hintCharCount);
    }

    // Send input to a specific session by ID (safe against session switches)
    sendInputToSession(sessionId, data, mobile) {
        const termData = this.terminals.get(sessionId);
        const wsOpen = termData?.ws?.readyState === WebSocket.OPEN;
        data = this._sanitizeTerminalClientInput(data);
        if (!data) return true; // nothing left to send
        // Log control chars as escape notation
        const displayData = data.replace(/[\x00-\x1f]/g, c => `\\x${c.charCodeAt(0).toString(16).padStart(2,'0')}`);
        flog('TERM-INPUT', `sendInputToSession: sessionId=${sessionId}, data="${displayData}" (len=${data.length}), wsOpen=${wsOpen}`);
        if (termData && termData.ws && wsOpen) {
            if (this.inputBlocked(sessionId)) return false;
            this._sendTerminalMessage(termData.ws, sessionId, 'input', data, 0, mobile);
            return true;
        }
        return false;
    }

    _sanitizeTerminalClientInput(data) {
        if (!data) return data;
        return String(data)
            .replace(/\x1b\[[0-9;?<>]*[Rc]/g, '')
            .replace(/\x1b\[[<][0-9;?<>]*u/g, '')
            .replace(/\x1b\]1[01];[^\x07\x1b\r\n]*(?:\x07|\x1b\\)/g, '')
            .replace(/\[O(?=(?:\[[0-9;?<>]*[Rcu]|\]1[01];))/g, '')
            .replace(/\[[0-9;?<>]*[Rc]/g, '')
            .replace(/\[[<][0-9;?<>]*u/g, '')
            .replace(/\]1[01];[^\r\n\\\x07]*(?:\\|\x07)/g, '');
    }

    // Every message with terminal input leaves through here. It carries an id,
    // and what the prompt held before it is kept, so that a refusal that comes
    // back later can be taken out of what the page believes the agent has.
    _sendTerminalMessage(ws, sessionId, type, text, backspaces = 0, mobile) {
        const id = String(this._inputSeq = (this._inputSeq || 0) + 1);
        const bar = document.getElementById('mobile-terminal-input');
        const op = {
            id, type, text, mobile,
            keys: '\x7f'.repeat(backspaces) + text + (type === 'submit_line' || type === 'type_line' ? '\r' : ''),
            erase: backspaces,
            known: this._knownInput.get(sessionId) ?? '',
            synced: (sessionId === this.activeSessionId && bar?._lastSyncedValue) || '',
        };
        if (!this._sentInput.has(sessionId)) this._sentInput.set(sessionId, []);
        const ops = this._sentInput.get(sessionId);
        ops.push(op);
        if (ops.length > 200) ops.shift();
        ws.send(JSON.stringify({ type, id, data: type === 'complex_edit' ? { backspaces, text } : text }));
        this._trackInput(sessionId, op.keys);
    }

    // Takes a refused message out of the record and works out again, from the
    // messages after it, what the prompt of the agent holds.
    _forgetRefusedInput(sessionId, data) {
        const ops = this._sentInput.get(sessionId) || [];
        const text = data.text || '';
        let at = ops.length - 1;
        while (at >= 0 && (data.id ? ops[at].id !== data.id : ops[at].type !== data.kind || ops[at].text !== text)) at--;
        if (at < 0 || ops[at].replaced) return;
        const refused = ops[at];
        // What reached the agent of a refused message: the erasing of an edit,
        // or part of a line, which the server clears before the next write.
        const reached = !data.erased ? '' : (refused.type === 'complex_edit' ? '\x7f'.repeat(refused.erase) : '\x15');
        let { known, synced } = refused;
        known = this._lineAfter(known, reached);
        synced = this._lineAfter(synced, reached, false);
        ops.splice(at, 1);
        for (const op of ops.slice(at)) {
            op.known = known;
            op.synced = synced;
            known = this._lineAfter(known, op.keys);
            synced = this._lineAfter(synced, op.keys, false);
        }
        this._knownInput.set(sessionId, known);
        const bar = document.getElementById('mobile-terminal-input');
        if (bar && sessionId === this.activeSessionId) bar._lastSyncedValue = synced;
    }

    // Update _knownInput based on what was sent to the terminal
    _trackInput(sessionId, data) {
        const current = this._lineAfter(this._knownInput.get(sessionId) ?? '', data);
        this._knownInput.set(sessionId, current);
        flog('TERM-TRACK', `_knownInput[${sessionId.slice(0,8)}] = "${current}" (len=${current.length})`);
    }

    // What the prompt holds after these keys. A line break submits the line,
    // except in text the mobile bar synced, where only Enter (\r) does.
    _lineAfter(current, data, newlineSubmits = true) {
        for (let i = 0; i < data.length; i++) {
            const ch = data[i];
            if (ch === '\x1b') {
                // ESC: skip entire ANSI escape sequence
                // CSI sequences: ESC [ ... <final byte 0x40-0x7E>
                // SS3 sequences: ESC O <char>
                // Two-char sequences: ESC <char>
                if (i + 1 < data.length) {
                    const next = data[i + 1];
                    if (next === '[') {
                        // CSI: skip until final byte (letter/@/~)
                        i += 2;
                        while (i < data.length && data.charCodeAt(i) < 0x40) i++;
                        // i now points at final byte, loop increment will skip it
                    } else if (next === 'O') {
                        // SS3: skip ESC O <char>
                        i += 2;
                    } else if (next === ']' || next === 'P' || next === '^' || next === '_') {
                        // OSC/DCS/PM/APC terminal responses (for example color
                        // queries like ESC ] 10 ; rgb:... ST) are input bytes
                        // from xterm to the PTY, not user prompt text.
                        i += 2;
                        while (i < data.length) {
                            if (data[i] === '\x07') break; // BEL terminator
                            if (data[i] === '\x1b' && data[i + 1] === '\\') {
                                i += 1; // ST terminator; loop increment skips it
                                break;
                            }
                            i++;
                        }
                    } else {
                        // Two-char escape: ESC <char>
                        i += 1;
                    }
                }
            } else if (ch === '\x7f') {
                // Backspace: remove last char
                current = current.slice(0, -1);
            } else if (ch === '\n' && !newlineSubmits) {
                current += ch;
            } else if (ch === '\r' || ch === '\n') {
                // Enter: line submitted, reset
                current = '';
            } else if (ch === '\x15') {
                // Ctrl+U: clear line
                current = '';
            } else if (ch.charCodeAt(0) >= 32) {
                // Printable char: append
                current += ch;
            }
            // Ignore other control chars
        }
        return current;
    }

    /**
     * Debounced sync of terminal prompt line content to the mobile input.
     * Only runs on mobile, in terminal mode (not SV), when the input isn't focused.
     */
    /**
     * Suppress mobile input sync briefly (e.g. after editor close sends text
     * to terminal — the terminal echo hasn't stabilized yet and would clobber
     * the mobile input with truncated content).
     */
    suppressMobileSync(ms = 600) {
        this._mobileSyncSuppressedUntil = Date.now() + ms;
        flog('MOBILE-SYNC', `suppressMobileSync: suppressed for ${ms}ms`);
    }

    _scheduleMobileInputSync(sessionId) {
        if (window.innerWidth > 768) return; // Desktop — no sync needed
        if (sessionId !== this.activeSessionId) return; // Not the visible session

        clearTimeout(this._mobileInputSyncTimer);
        this._mobileInputSyncTimer = setTimeout(() => {
            // Check suppression guard (set by editor close / SV toggle)
            if (this._mobileSyncSuppressedUntil && Date.now() < this._mobileSyncSuppressedUntil) {
                flog('MOBILE-SYNC', `_scheduleMobileInputSync: skipped (suppressed for ${this._mobileSyncSuppressedUntil - Date.now()}ms more)`);
                return;
            }

            const mobileInput = document.getElementById('mobile-terminal-input');
            if (!mobileInput || document.activeElement === mobileInput) {
                flog('MOBILE-SYNC', `_scheduleMobileInputSync: skipped (input focused or missing)`);
                return;
            }

            const knownValue = this._knownInput.get(sessionId) ?? '';
            if (knownValue && mobileInput.value !== knownValue) {
                flog('MOBILE-SYNC', `_scheduleMobileInputSync: updating mobile input from _knownInput: old="${mobileInput.value}" (len=${mobileInput.value.length}) -> new="${knownValue}" (len=${knownValue.length})`);
                mobileInput.value = knownValue;
                mobileInput._lastSyncedValue = knownValue;
                if (knownValue.indexOf('\n') === -1) {
                    mobileInput.style.height = '44px';
                    mobileInput.style.overflow = 'hidden';
                }
            }
        }, 100);
    }

    /**
     * Read the current terminal input content for a session.
     * Claude Code's TUI places the cursor below the input line, so we scan
     * backwards from the cursor to find the prompt line (starts with ❯).
     * Placeholder/suggestion text (e.g. 'Try "fix lint errors"') is rendered
     * with the dim attribute — we detect and ignore it.
     */
    getSessionLineContent(sessionId) {
        const termData = this.terminals.get(sessionId);
        if (!termData?.terminal) {
            flog('TERM-READ', `getSessionLineContent: no terminal for sessionId=${sessionId}`);
            return '';
        }
        const buf = termData.terminal.buffer.active;
        const cursorRow = buf.cursorY + buf.baseY;
        flog('TERM-READ', `getSessionLineContent: sessionId=${sessionId}, cursorY=${buf.cursorY}, baseY=${buf.baseY}, cursorRow=${cursorRow}`);

        // Scan backwards (up to 10 rows) looking for the prompt line
        for (let i = cursorRow; i >= Math.max(0, cursorRow - 10); i--) {
            const line = buf.getLine(i);
            if (!line) continue;
            const text = line.translateToString(true).trimEnd();
            // Claude Code prompt: ❯ <user input>
            const match = text.match(/^❯\s*(.*)/);
            if (match) {
                let afterPrompt = match[1] || '';
                if (!afterPrompt) {
                    flog('TERM-READ', `getSessionLineContent: found prompt at row=${i}, empty input -> ""`);
                    return '';
                }
                // Check if the text after ❯ is placeholder (dim attribute).
                const promptIdx = text.indexOf('❯');
                let dimChecked = false;
                let charsChecked = 0;
                for (let col = promptIdx + 1; col < line.length; col++) {
                    const cell = line.getCell(col);
                    if (!cell) break;
                    const ch = cell.getChars();
                    if (!ch || !ch.trim()) continue;
                    charsChecked++;
                    if (charsChecked >= 2) {
                        dimChecked = true;
                        if (cell.isDim()) {
                            flog('TERM-READ', `getSessionLineContent: found prompt at row=${i}, dim text (placeholder) -> ""`);
                            return '';
                        }
                        break;
                    }
                }

                // Read wrapped continuation lines (isWrapped = soft line wrap)
                let wrappedRows = 0;
                for (let j = i + 1; j <= cursorRow; j++) {
                    const nextLine = buf.getLine(j);
                    if (!nextLine || !nextLine.isWrapped) break;
                    afterPrompt += nextLine.translateToString(true).trimEnd();
                    wrappedRows++;
                }

                flog('TERM-READ', `getSessionLineContent: found prompt at row=${i}, wrappedRows=${wrappedRows}, content="${afterPrompt}" (len=${afterPrompt.length}, dimChecked=${dimChecked})`);
                return afterPrompt;
            }
        }
        // Fallback: try cursor line, strip common prompts
        const cursorLine = buf.getLine(cursorRow);
        if (!cursorLine) {
            flog('TERM-READ', `getSessionLineContent: no cursor line at row=${cursorRow} -> ""`);
            return '';
        }
        const text = cursorLine.translateToString(true).trimEnd();
        const result = text.replace(/^[\s]*[❯>$%#]\s*/, '');
        flog('TERM-READ', `getSessionLineContent: fallback, cursorLine="${text}" -> "${result}"`);
        return result;
    }

    /**
     * Detect current Claude Code mode by scanning the xterm buffer for the
     * status-bar strings the TUI prints. Returns { key, label, icon }.
     * Falls back to 'default' when no marker is found.
     */
    detectClaudeMode(sessionId) {
        const termData = this.terminals.get(sessionId);
        if (!termData?.terminal) return { key: 'default', label: 'default', icon: '⏵' };

        const buf = termData.terminal.buffer.active;
        // Scan the last 60 rows of the active buffer — the status bar is near the bottom
        const start = Math.max(0, buf.baseY + buf.cursorY - 60);
        const end = buf.baseY + buf.cursorY + 2;
        let combined = '';
        for (let i = start; i <= end; i++) {
            const line = buf.getLine(i);
            if (!line) continue;
            combined += line.translateToString(true).toLowerCase() + '\n';
        }

        // Order matters: check stronger signals first
        if (/plan mode (is )?on|⏸ plan mode/.test(combined)) {
            return { key: 'plan', label: 'plan mode', icon: '⏸' };
        }
        if (/bypass(ing)? permissions|--dangerously-skip/.test(combined)) {
            return { key: 'bypass', label: 'bypass perms', icon: '⚠' };
        }
        if (/auto-accept edits|accept edits on|⏵⏵/.test(combined)) {
            return { key: 'auto', label: 'auto-accept', icon: '⏵⏵' };
        }
        return { key: 'default', label: 'default', icon: '⏵' };
    }

    /**
     * Send Shift+Tab to the active PTY. Claude Code TUI uses Shift+Tab
     * to cycle through edit modes (default → auto-accept → plan → default).
     * CSI Z is the standard xterm sequence for shift-tab (backtab).
     */
    sendShiftTab(sessionId) {
        const termData = this.terminals.get(sessionId);
        if (!termData?.ws || termData.ws.readyState !== WebSocket.OPEN) return;
        if (this.inputBlocked(sessionId)) return;
        termData.ws.send(JSON.stringify({ type: 'input', data: '\x1b[Z' }));
    }

    // Focus active terminal (desktop only - mobile terminal is read-only)
    focus() {
        if (this.activeSessionId && window.innerWidth > 768) {
            if (this.structuredViewActive.get(this.activeSessionId)) {
                const view = window.structuredView?.views?.get(this.activeSessionId);
                if (view?.textarea) {
                    view.textarea.focus();
                    return;
                }
            }
            const termData = this.terminals.get(this.activeSessionId);
            if (termData && termData.terminal) {
                termData.terminal.focus();
            }
        }
    }

    // Clear active terminal
    clear() {
        if (this.activeSessionId) {
            const termData = this.terminals.get(this.activeSessionId);
            if (termData && termData.terminal) {
                termData.terminal.clear();
            }
        }
    }

    // Get text content of the current line in the active terminal
    getActiveLineContent() {
        if (this.activeSessionId) {
            const termData = this.terminals.get(this.activeSessionId);
            if (termData && termData.terminal) {
                const buf = termData.terminal.buffer.active;
                const line = buf.getLine(buf.cursorY + buf.baseY);
                return line ? line.translateToString(true) : '';
            }
        }
        return '';
    }

    // Paste to active terminal
    paste(text) {
        if (this.activeSessionId) {
            this.sendInput(text);
        }
    }

    // Dispose all terminals
    disposeAll() {
        this.terminals.forEach((termData, sessionId) => {
            this.disconnect(sessionId);
        });
        this.terminals.clear();
        this.activeSessionId = null;
    }
}

class CodexSlashPalette {
    constructor(manager) {
        this.manager = manager;
        this.open = false;
        this.sessionId = null;
        this.mode = 'root';
        this.query = '';
        this.items = [];
        this.selected = 0;
        this.loading = false;
        this.error = '';
        this.selectedModel = null;
        this.selectedEffort = '';
        this.searchTimer = null;
        this.boundKeydown = (event) => this.handleKeydown(event);
        this.agyRootCommands = [
            { id: 'help', label: '/help', description: 'Show OpenPoet and Antigravity slash commands' },
            { id: 'status', label: '/status', description: 'Show the Antigravity conversation, model, effort and mode' },
            { id: 'model', label: '/model', description: 'Choose model and thinking level' },
            { id: 'mode', label: '/mode', description: 'Choose the Antigravity mode (default, accept edits, plan...)' },
            { id: 'stop', label: '/stop', description: 'Cancel the running Antigravity turn' }
        ];
        this.rootCommands = [
            { id: 'help', label: '/help', description: 'Show the slash commands supported by OpenPoet' },
            { id: 'status', label: '/status', description: 'Show Codex session, thread, model, and permission status' },
            { id: 'resume', label: '/resume', description: 'Resume a Codex thread from this project' },
            { id: 'model', label: '/model', description: 'Choose model, reasoning effort, and service tier' },
            { id: 'permissions', label: '/permissions', description: 'Choose the permission preset for future turns' },
            { id: 'compact', label: '/compact', description: 'Compact the current Codex thread' },
            { id: 'new', label: '/new', description: 'Start a fresh Codex thread in this OpenPoet session' },
            { id: 'stop', label: '/stop', description: 'Interrupt the active Codex turn' }
        ];
    }

    handleData(sessionId, data) {
        if (this.open) {
            if (this.sessionId !== sessionId) {
                this.close();
                return false;
            }
            this.consume(data);
            return true;
        }

        if (data !== '/' || !this.manager.isCodexAppServerSession(sessionId)) return false;
        const knownInput = this.manager._knownInput.get(sessionId) || '';
        if (knownInput.length > 0) return false;

        this.openRoot(sessionId);
        return true;
    }

    openRoot(sessionId) {
        this.open = true;
        this.sessionId = sessionId;
        this.mode = 'root';
        this.query = '';
        this.items = [...this.currentRootCommands()];
        this.selected = 0;
        this.loading = false;
        this.error = '';
        this.selectedModel = null;
        this.selectedEffort = '';
        this.render();
        document.addEventListener('keydown', this.boundKeydown, true);
    }

    consume(data) {
        if (data === '\x1b' || data === '\x03') {
            this.close();
            return;
        }
        if (data === '\r' || data === '\n' || data === '\t') {
            this.activateSelected();
            return;
        }
        if (data === '\x1b[A') {
            this.move(-1);
            return;
        }
        if (data === '\x1b[B') {
            this.move(1);
            return;
        }
        if (data === '\x7f' || data === '\b') {
            if (this.query.length > 0) {
                this.query = this.query.slice(0, -1);
                this.refreshItems();
            } else {
                this.close();
            }
            return;
        }
        if (/^[\x20-\x7e]+$/.test(data)) {
            this.query += data.replace(/^\//, '');
            this.refreshItems();
        }
    }

    handleKeydown(event) {
        if (!this.open) return;

        const data = this.keyData(event);
        if (!data) return;

        event.preventDefault();
        event.stopPropagation();
        this.consume(data);
    }

    keyData(event) {
        if (event.key === 'Escape') return '\x1b';
        if (event.ctrlKey && !event.metaKey && !event.altKey && event.key.toLowerCase() === 'c') return '\x03';
        if (event.metaKey || event.altKey || event.ctrlKey) return '';
        if (event.key === 'Enter') return '\r';
        if (event.key === 'Tab') return '\t';
        if (event.key === 'Backspace') return '\x7f';
        if (event.key === 'ArrowUp') return '\x1b[A';
        if (event.key === 'ArrowDown') return '\x1b[B';
        if (event.key && event.key.length === 1) return event.key;
        return '';
    }

    move(delta) {
        if (!this.items.length) return;
        this.selected = (this.selected + delta + this.items.length) % this.items.length;
        this.render();
        this.scrollSelectedIntoView();
    }

    setSelected(index) {
        const next = Number(index);
        if (!Number.isFinite(next) || next < 0 || next >= this.items.length || next === this.selected) return;
        this.selected = next;
        const el = document.getElementById('codex-slash-palette');
        if (!el) return;
        el.querySelectorAll('.codex-slash-item').forEach((btn, idx) => {
            btn.classList.toggle('active', idx === this.selected);
        });
    }

    scrollSelectedIntoView() {
        const el = document.getElementById('codex-slash-palette');
        const active = el?.querySelector?.('.codex-slash-item.active');
        active?.scrollIntoView?.({ block: 'nearest' });
    }

    refreshItems() {
        if (this.mode === 'root') {
            const q = this.query.toLowerCase();
            this.items = this.currentRootCommands().filter(item =>
                item.label.toLowerCase().includes(q) || item.description.toLowerCase().includes(q)
            );
            this.selected = 0;
            this.render();
            return;
        }

        if (this.mode === 'resume') {
            clearTimeout(this.searchTimer);
            this.searchTimer = setTimeout(() => this.loadResumeThreads(), 180);
            this.render();
            return;
        }

        const q = this.query.toLowerCase();
        const source = this.sourceItems || [];
        this.items = source.filter(item =>
            item.label.toLowerCase().includes(q) || (item.description || '').toLowerCase().includes(q)
        );
        this.selected = 0;
        this.render();
    }

    async activateSelected() {
        if (this.loading || !this.items.length) return;
        const item = this.items[this.selected];
        if (!item || item.disabled) return;

        try {
            if (this.mode === 'root') {
                await this.openCommand(item.id);
            } else if (this.mode === 'model') {
                await this.chooseModel(item);
            } else if (this.mode === 'model-effort') {
                this.selectedEffort = item.value || '';
                if (this.selectedModel?.serviceTiers?.length) {
                    this.openServiceTierStep();
                } else {
                    await this.applyModel('');
                }
            } else if (this.mode === 'model-tier') {
                await this.applyModel(item.value || '');
            } else if (this.mode === 'permissions') {
                if (item.kind === 'profile') {
                    await this.applyPermissionProfile(item.id);
                } else {
                    await this.applyPermissions(item.id);
                }
            } else if (this.mode === 'resume') {
                await this.applyResume(item.id);
            } else if (this.mode === 'confirm') {
                await this.applyConfirmation(item);
            } else if (this.mode === 'agy-mode') {
                this.loading = true;
                this.render();
                await this.manager.requestCodexCommand(this.sessionId, 'mode/set', { mode: item.id });
                this.finish(`Mode set to ${item.label}`);
            }
        } catch (err) {
            this.error = err?.message || String(err);
            this.loading = false;
            this.render();
        }
    }

    isAgy() {
        return !!this.sessionId && this.manager.isAntigravityACPSession(this.sessionId);
    }

    // Antigravity sessions get OpenPoet's commands plus the ones agy
    // announced (available_commands_update), which run as prompts.
    currentRootCommands() {
        if (!this.isAgy()) return this.rootCommands;
        const state = this.manager._codexState.get(this.sessionId) || {};
        const native = (Array.isArray(state.availableCommands) ? state.availableCommands : [])
            .filter(cmd => cmd && cmd.name && !this.agyRootCommands.some(item => item.id === cmd.name))
            .map(cmd => ({
                id: `agy:${cmd.name}`,
                label: `/${cmd.name}`,
                description: cmd.description || 'Antigravity command',
                meta: cmd.hint || 'agy',
                command: cmd
            }));
        return [...this.agyRootCommands, ...native];
    }

    async runAgyCommand(cmd) {
        if (cmd.hint) {
            // The command takes an argument: leave "/name " on the input line.
            this.close();
            this.manager.sendInputToSession(this.sessionId, `/${cmd.name} `);
            this.manager.focus();
            return;
        }
        this.loading = true;
        this.render();
        await this.manager.requestCodexCommand(this.sessionId, 'input/send', { text: `/${cmd.name}` });
        this.finish(`/${cmd.name} sent`);
    }

    async loadModes() {
        this.mode = 'agy-mode';
        this.title = 'Choose Mode';
        this.query = '';
        const state = this.manager._codexState.get(this.sessionId) || {};
        const modes = Array.isArray(state.availableModes) && state.availableModes.length
            ? state.availableModes
            : [{ id: 'default' }, { id: 'accept-edits' }, { id: 'plan' }];
        this.sourceItems = modes.map(mode => ({
            id: mode.id,
            label: mode.name || mode.id,
            description: mode.description || '',
            meta: mode.id === state.mode ? 'current' : ''
        }));
        this.items = [...this.sourceItems];
        this.selected = 0;
        this.render();
    }

    async openCommand(commandId) {
        this.query = '';
        this.error = '';
        const item = this.items[this.selected];
        if (item?.command && String(commandId).startsWith('agy:')) {
            await this.runAgyCommand(item.command);
            return;
        }
        if (commandId === 'mode') {
            await this.loadModes();
            return;
        }
        if (commandId === 'help') {
            await this.runHelp();
        } else if (commandId === 'model') {
            await this.loadModels();
        } else if (commandId === 'permissions') {
            await this.loadPermissions();
        } else if (commandId === 'resume') {
            await this.loadResumeThreads();
        } else if (commandId === 'status') {
            await this.runStatus();
        } else if (commandId === 'compact') {
            this.openConfirmation('Compact Thread', 'Start Codex compaction for the current thread', 'thread/compact', 'Compaction requested');
        } else if (commandId === 'new') {
            this.openConfirmation('New Thread', 'Start a fresh Codex thread and clear the terminal view', 'thread/new', 'New Codex thread started');
        } else if (commandId === 'stop') {
            await this.runStop();
        }
    }

    async runHelp() {
        this.loading = true;
        this.render();
        await this.manager.requestCodexCommand(this.sessionId, 'help/read', {});
        this.finish('Help written to terminal');
    }

    async runStatus() {
        this.loading = true;
        this.render();
        await this.manager.requestCodexCommand(this.sessionId, 'status/read', {});
        this.finish('Status written to terminal');
    }

    async runStop() {
        this.loading = true;
        this.render();
        await this.manager.requestCodexCommand(this.sessionId, 'turn/stop', {});
        this.finish('Stop requested');
    }

    openConfirmation(title, description, action, successMessage) {
        this.mode = 'confirm';
        this.title = title;
        this.query = '';
        this.confirmAction = action;
        this.confirmSuccessMessage = successMessage;
        this.sourceItems = [
            { id: 'confirm', label: 'Confirm', description, value: true },
            { id: 'cancel', label: 'Cancel', description: 'Return to the terminal without changing the session', value: false }
        ];
        this.items = [...this.sourceItems];
        this.selected = 0;
        this.render();
    }

    async applyConfirmation(item) {
        if (!item.value) {
            this.finish('Cancelled');
            return;
        }
        this.loading = true;
        this.render();
        await this.manager.requestCodexCommand(this.sessionId, this.confirmAction, {});
        this.finish(this.confirmSuccessMessage || 'Done');
    }

    async loadModels() {
        this.mode = 'model';
        this.title = 'Choose Model';
        this.loading = true;
        this.items = [];
        this.render();
        const result = await this.manager.requestCodexCommand(this.sessionId, 'model/list', { limit: 100 });
        const models = Array.isArray(result?.data) ? result.data : [];
        this.sourceItems = [
            { id: 'default', label: 'Session model', description: 'Back to the model and effort this session was started with (request, project or global setting)', model: null },
            ...models.map(model => ({
                id: model.model || model.id,
                label: model.displayName || model.model || model.id,
                description: model.description || model.model || model.id,
                meta: model.model || model.id,
                model
            }))
        ];
        this.items = [...this.sourceItems];
        this.loading = false;
        this.selected = 0;
        this.render();
    }

    async chooseModel(item) {
        if (!item.model) {
            await this.manager.requestCodexCommand(this.sessionId, 'model/set', { model: 'default' });
            this.finish('Model back to the session setting');
            return;
        }
        this.selectedModel = item.model;
        const efforts = Array.isArray(item.model.supportedReasoningEfforts) ? item.model.supportedReasoningEfforts : [];
        if (efforts.length) {
            this.mode = 'model-effort';
            this.title = 'Choose Reasoning Effort';
            this.query = '';
            this.sourceItems = [
                {
                    id: 'default',
                    label: 'Session effort',
                    description: 'Keep the effort this session was started with (request, project or global setting)',
                    value: ''
                },
                ...efforts.map(effort => ({
                    id: effort.reasoningEffort,
                    label: effort.reasoningEffort,
                    description: effort.description || '',
                    value: effort.reasoningEffort
                }))
            ];
            this.items = [...this.sourceItems];
            this.selected = 0;
            this.render();
        } else if (item.model.serviceTiers?.length) {
            this.selectedEffort = '';
            this.openServiceTierStep();
        } else {
            this.selectedEffort = '';
            await this.applyModel('');
        }
    }

    openServiceTierStep() {
        this.mode = 'model-tier';
        this.title = 'Choose Service Tier';
        this.query = '';
        const tiers = Array.isArray(this.selectedModel?.serviceTiers) ? this.selectedModel.serviceTiers : [];
        this.sourceItems = [
            {
                id: 'default',
                label: this.selectedModel?.defaultServiceTier ? `Default (${this.selectedModel.defaultServiceTier})` : 'Default',
                description: 'Use the model default service tier',
                value: ''
            },
            ...tiers.map(tier => ({
                id: tier.id,
                label: tier.name || tier.id,
                description: tier.description || '',
                value: tier.id
            }))
        ];
        this.items = [...this.sourceItems];
        this.selected = 0;
        this.render();
    }

    async applyModel(serviceTier) {
        const model = this.selectedModel?.model || this.selectedModel?.id;
        if (!model) return;
        await this.manager.requestCodexCommand(this.sessionId, 'model/set', {
            model,
            reasoningEffort: this.selectedEffort || '',
            serviceTier: serviceTier || ''
        });
        this.finish(`Model set to ${model}`);
    }

    async loadPermissions() {
        this.mode = 'permissions';
        this.title = 'Choose Permissions';
        this.loading = true;
        this.items = [];
        this.render();
        const result = await this.manager.requestCodexCommand(this.sessionId, 'permissions/list', {});
        const presets = Array.isArray(result?.presets) ? result.presets : [];
        const currentMeta = result?.current ? `${result.current.approvalPolicy} / ${result.current.sandboxMode}` : '';
        const profiles = Array.isArray(result?.profiles?.data) ? result.profiles.data : [];
        this.sourceItems = presets.map(preset => ({
            id: preset.id,
            kind: 'preset',
            label: preset.label || preset.id,
            description: preset.description || '',
            meta: currentMeta
        }));
        if (profiles.length) {
            this.sourceItems.push(...profiles.map(profile => ({
                id: profile.id,
                kind: 'profile',
                label: profile.id,
                description: profile.description || 'Custom profile listed by Codex',
                meta: result?.profileApplySupported ? 'profile' : 'profile / list-only',
                disabled: !result?.profileApplySupported
            })));
        }
        this.items = [...this.sourceItems];
        this.loading = false;
        this.selected = 0;
        this.render();
    }

    async applyPermissions(preset) {
        await this.manager.requestCodexCommand(this.sessionId, 'permissions/set', { preset });
        this.finish(`Permissions set: ${preset}`);
    }

    async applyPermissionProfile(profile) {
        await this.manager.requestCodexCommand(this.sessionId, 'permissions/set', { profile });
        this.finish(`Permission profile set: ${profile}`);
    }

    async loadResumeThreads() {
        this.mode = 'resume';
        this.title = 'Resume Thread';
        this.loading = true;
        this.error = '';
        this.render();
        const result = await this.manager.requestCodexCommand(this.sessionId, 'resume/list', {
            searchTerm: this.query,
            limit: 20
        });
        const threads = Array.isArray(result?.data) ? result.data : [];
        this.items = threads.map(thread => ({
            id: thread.id,
            label: thread.name || thread.preview || thread.id,
            description: thread.preview || thread.cwd || '',
            meta: this.formatThreadMeta(thread)
        }));
        this.sourceItems = [...this.items];
        this.loading = false;
        this.selected = 0;
        this.render();
        this.scrollSelectedIntoView();
    }

    async applyResume(threadId) {
        const sessionId = this.sessionId;
        const result = await this.manager.requestCodexCommand(sessionId, 'resume/apply', { threadId });
        this.manager._codexTranscriptLoaded.delete(sessionId);
        if (!this.manager.applyCodexTranscriptSnapshot(sessionId, result?.transcript)) {
            await this.manager.refreshCodexTranscript(sessionId, { force: true });
        }
        this.finish(`Resumed ${threadId.slice(0, 10)}`);
    }

    finish(message) {
        const agent = this.isAgy() ? 'Antigravity' : 'Codex';
        this.close();
        window.app?.showToast?.(agent, message, 'success');
        this.manager.focus();
    }

    close() {
        clearTimeout(this.searchTimer);
        this.open = false;
        this.sessionId = null;
        this.query = '';
        this.items = [];
        this.sourceItems = [];
        this.error = '';
        const el = document.getElementById('codex-slash-palette');
        if (el) el.remove();
        document.removeEventListener('keydown', this.boundKeydown, true);
        this.manager.focus();
    }

    render() {
        const wrapper = document.getElementById(this.manager.containerWrapperId);
        if (!wrapper || !this.open) return;
        let el = document.getElementById('codex-slash-palette');
        if (!el) {
            el = document.createElement('div');
            el.id = 'codex-slash-palette';
            el.className = 'codex-slash-palette';
            wrapper.appendChild(el);
        }

        const title = this.title || 'Codex Commands';
        const queryText = this.mode === 'root' ? `/${this.query}` : this.query;
        const rows = this.items.map((item, idx) => `
            <button type="button" class="codex-slash-item ${idx === this.selected ? 'active' : ''} ${item.disabled ? 'disabled' : ''}" data-index="${idx}" ${item.disabled ? 'disabled' : ''}>
                <span class="codex-slash-item-main">
                    <span class="codex-slash-label">${this.escape(item.label)}</span>
                    <span class="codex-slash-desc">${this.escape(item.description || '')}</span>
                </span>
                ${item.meta ? `<span class="codex-slash-meta">${this.escape(item.meta)}</span>` : ''}
            </button>
        `).join('');

        el.innerHTML = `
            <div class="codex-slash-header">
                <span>${this.escape(title)}</span>
                <kbd>Esc</kbd>
            </div>
            <div class="codex-slash-query">${this.escape(queryText || '/')}</div>
            <div class="codex-slash-list">
                ${this.loading ? '<div class="codex-slash-empty">Loading...</div>' : ''}
                ${!this.loading && this.error ? `<div class="codex-slash-error">${this.escape(this.error)}</div>` : ''}
                ${!this.loading && !this.error && rows ? rows : ''}
                ${!this.loading && !this.error && !rows ? '<div class="codex-slash-empty">No matches</div>' : ''}
            </div>
            <div class="codex-slash-footer">Type to filter, Enter to select</div>
        `;

        el.querySelectorAll('.codex-slash-item').forEach(btn => {
            btn.addEventListener('mouseenter', () => {
                this.setSelected(btn.dataset.index);
            });
            btn.addEventListener('pointerdown', (event) => {
                event.preventDefault();
                this.selected = Number(btn.dataset.index) || 0;
                this.activateSelected();
            });
            btn.addEventListener('click', () => {
                this.selected = Number(btn.dataset.index) || 0;
                this.activateSelected();
            });
        });
    }

    formatThreadMeta(thread) {
        const parts = [];
        const status = typeof thread.status === 'string' ? thread.status : thread.status?.type;
        if (status) parts.push(status);
        if (thread.updatedAt) {
            parts.push(new Date(thread.updatedAt * 1000).toLocaleDateString());
        }
        return parts.join(' / ');
    }

    escape(value) {
        return String(value ?? '').replace(/[&<>"']/g, ch => ({
            '&': '&amp;',
            '<': '&lt;',
            '>': '&gt;',
            '"': '&quot;',
            "'": '&#39;'
        }[ch]));
    }
}

// Initialize terminal manager with new wrapper ID
window.terminalManager = new TerminalManager('terminal-containers-wrapper');

// Handle paste events in terminal wrapper
document.addEventListener('DOMContentLoaded', () => {
    const wrapper = document.getElementById('terminal-containers-wrapper');
    if (wrapper) {
        wrapper.addEventListener('paste', (e) => {
            // Don't intercept paste when SV is active — let SV textarea handle it
            const tm = window.terminalManager;
            if (tm?.activeSessionId && tm.structuredViewActive.get(tm.activeSessionId)) {
                return;
            }
            // If clipboard contains an image, let files.js handle it
            const items = e.clipboardData?.items;
            if (items) {
                for (const item of items) {
                    if (item.type.indexOf('image') !== -1) {
                        return;
                    }
                }
            }
            // If image paste modal is open, don't interfere
            const imgDialog = document.getElementById('image-paste-dialog');
            if (imgDialog && !imgDialog.classList.contains('hidden')) {
                return;
            }
            const text = e.clipboardData.getData('text');
            if (text && tm) {
                tm.paste(text);
                e.preventDefault();
            }
        });
    }

    // Mobile scroll navigation buttons
    const btnScrollTop = document.getElementById('btn-scroll-top');
    const btnScrollBottom = document.getElementById('btn-scroll-bottom');

    if (btnScrollTop) {
        btnScrollTop.addEventListener('click', () => {
            const tm = window.terminalManager;
            if (tm && tm.activeSessionId) {
                // If structured view is active, scroll it instead
                if (tm.structuredViewActive.get(tm.activeSessionId) && window.structuredView) {
                    const view = window.structuredView.views.get(tm.activeSessionId);
                    if (view && view.messagesEl) {
                        view.messagesEl.scrollTop = 0;
                        return;
                    }
                }
                const termData = tm.terminals.get(tm.activeSessionId);
                if (termData && termData.terminal) {
                    // Cancel any ongoing momentum
                    if (termData._cancelMomentum) termData._cancelMomentum();
                    tm._jumpScroll(termData, false);
                }
            }
        });
    }

    if (btnScrollBottom) {
        btnScrollBottom.addEventListener('click', () => {
            const tm = window.terminalManager;
            if (tm && tm.activeSessionId) {
                // If structured view is active, scroll it instead
                if (tm.structuredViewActive.get(tm.activeSessionId) && window.structuredView) {
                    const view = window.structuredView.views.get(tm.activeSessionId);
                    if (view && view.messagesEl) {
                        view.messagesEl.scrollTop = view.messagesEl.scrollHeight;
                        view.userScrolled = false;
                        return;
                    }
                }
                const termData = tm.terminals.get(tm.activeSessionId);
                if (termData && termData.terminal) {
                    if (termData._cancelMomentum) termData._cancelMomentum();
                    tm.syncViewport(termData);
                    tm.clearScrollLock(termData);
                    tm._jumpScroll(termData, true);
                }
            }
        });
    }
});
