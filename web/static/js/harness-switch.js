/**
 * HarnessSwitchModal — Switch an active or ended session to another harness
 * while preserving the same session identity, task, worktree, plan, and
 * continuous transcript history.
 */
class HarnessSwitchModal {
    constructor() {
        this._overlay = null;
        this._boundTrigger = false;
        this._bindHeaderButton();
    }

    _bindHeaderButton() {
        const wire = () => {
            if (this._boundTrigger) return;
            const btn = document.getElementById('btn-switch-harness');
            if (!btn) return;
            this._boundTrigger = true;
            btn.addEventListener('click', () => {
                const sid = window.terminalManager?.activeSessionId;
                if (!sid) {
                    window.app?.showToast?.('Info', 'Open a session first to switch its harness', 'info');
                    return;
                }
                this.open(sid);
            });
        };
        if (document.readyState === 'loading') {
            document.addEventListener('DOMContentLoaded', wire, { once: true });
        } else {
            wire();
        }
    }

    _escapeHtml(str) {
        return String(str ?? '')
            .replace(/&/g, '&amp;')
            .replace(/</g, '&lt;')
            .replace(/>/g, '&gt;')
            .replace(/"/g, '&quot;')
            .replace(/'/g, '&#39;');
    }

    _backendLabel(backend) {
        return ({
            claude_code: 'Claude Code',
            antigravity: 'Antigravity (ACP)',
            codex: 'Codex (app-server)',
            opencode: 'OpenCode',
            copilot: 'GitHub Copilot',
            acp: 'ACP CLI',
        })[backend] || backend || 'Unknown';
    }

    _isTier2(backend) {
        return backend === 'opencode' || backend === 'copilot' || backend === 'acp';
    }

    _catalogHarnessFor(backend) {
        if (backend === 'claude_code' || backend === 'antigravity' || backend === 'codex' || backend === 'opencode') {
            return backend;
        }
        return '';
    }

    _defaultTargetFor(currentBackend) {
        switch (currentBackend) {
            case 'claude_code': return 'antigravity';
            case 'antigravity': return 'claude_code';
            case 'codex': return 'claude_code';
            default: return 'claude_code';
        }
    }

    // A switch is refused when neither the project nor Settings gives the target
    // a model and an effort. Offer those of the last session that ran on that
    // harness, preferring the same project, instead of a form that cannot pass.
    _lastUsedRuntime(backend, projectId, defaults) {
        const none = { model: '', effort: '' };
        if (!defaults) return none;
        const app = window.app;
        const project = (app.projects || []).find(p => p.id === projectId);
        let config = {};
        if (project?.backend === backend) {
            try { config = JSON.parse(project.backend_config || '{}') || {}; } catch { config = {}; }
        }
        const model = config.model || defaults[`default_model_${backend}`] || '';
        const effort = config.reasoning_effort || config.effort || defaults[`default_effort_${backend}`] || '';
        if (model && effort) return none;

        const known = s => s.backend === backend && s.status !== 'error' && (effort || s.effort)
            && s.model && s.model !== 'unknown' && !s.model.startsWith('<')
            && (!model || s.model === model);
        const last = (app.sessions || []).filter(known).sort((a, b) =>
            (b.project_id === projectId) - (a.project_id === projectId)
            || new Date(b.start_time) - new Date(a.start_time))[0];
        if (!last) return none;
        return { model: model ? '' : last.model, effort: effort ? '' : last.effort };
    }

    close() {
        if (this._overlay) {
            this._overlay.remove();
            this._overlay = null;
        }
    }

    async open(sessionId, opts = {}) {
        if (!sessionId || !window.app) return;
        this.close();

        let sess = null;
        let segInfo = null;
        let defaults = null;
        try {
            [sess, segInfo, defaults] = await Promise.all([
                window.app.api('GET', `/sessions/${encodeURIComponent(sessionId)}`),
                window.app.api('GET', `/sessions/${encodeURIComponent(sessionId)}/segments`).catch(() => null),
                window.app._loadRuntimeDefaults?.(true),
            ]);
        } catch (err) {
            window.app.showToast?.('Error', err.message || 'Could not load session details', 'error');
            return;
        }
        if (!sess) return;

        const currentBackend = sess.backend || 'claude_code';
        const initialTarget = opts.defaultBackend || this._defaultTargetFor(currentBackend);
        const segCount = Math.max(1, Number(segInfo?.segment_count || 1));

        const overlay = document.createElement('div');
        overlay.className = 'confirm-modal-overlay harness-switch-overlay';
        overlay.innerHTML = `
            <div class="confirm-modal harness-switch-modal" role="dialog" aria-modal="true" aria-labelledby="hs-modal-title">
                <div class="harness-switch-header">
                    <div>
                        <div id="hs-modal-title" class="confirm-modal-title">Switch Harness</div>
                        <div class="harness-switch-current">
                            Currently: <strong>${this._escapeHtml(this._backendLabel(currentBackend))}</strong>
                            ${sess.model && sess.model !== 'unknown' ? `· <span>${this._escapeHtml(sess.model)}</span>` : ''}
                            ${sess.effort ? `· <span>${this._escapeHtml(sess.effort)}</span>` : ''}
                            ${segCount > 1 ? `· <span class="hs-seg-badge">${segCount} segments</span>` : ''}
                        </div>
                    </div>
                    <button type="button" class="btn-icon btn-sm hs-close-btn" title="Close" aria-label="Close">
                        <svg width="16" height="16" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2">
                            <line x1="18" y1="6" x2="6" y2="18"></line>
                            <line x1="6" y1="6" x2="18" y2="18"></line>
                        </svg>
                    </button>
                </div>

                <form class="harness-switch-form">
                    <div class="harness-switch-body">
                        <div class="form-group">
                            <label for="hs-backend-select">Target Harness</label>
                            <select id="hs-backend-select" name="backend" class="form-select">
                                <optgroup label="Supported targets (full bidirectional history)">
                                    <option value="claude_code"${initialTarget === 'claude_code' ? ' selected' : ''}>Claude Code</option>
                                    <option value="antigravity"${initialTarget === 'antigravity' ? ' selected' : ''}>Antigravity (ACP)</option>
                                    <option value="codex"${initialTarget === 'codex' ? ' selected' : ''}>Codex (app-server)</option>
                                </optgroup>
                                <optgroup label="Unavailable as target in this version">
                                    <option value="opencode" disabled>OpenCode — disabled (CLI prompt arg exposes history / auto-runs)</option>
                                    <option value="copilot" disabled>GitHub Copilot — disabled (no handoff system prompt support)</option>
                                    <option value="acp" disabled>ACP CLI — disabled (CLI arg exposes history in ps)</option>
                                </optgroup>
                            </select>
                            <div class="hs-backend-hint">
                                OpenCode, Copilot, and generic ACP are disabled as targets in this version because they either expose history on the command line or cannot receive a handoff system prompt.
                            </div>
                        </div>

                        <div id="hs-model-effort-slot" class="hs-model-effort-grid"></div>

                        <div class="form-group">
                            <div class="hs-label-row">
                                <label for="hs-prompt-input">Initial prompt after switch (optional)</label>
                                <button type="button" class="hs-quick-chip" id="hs-chip-continue">Continue from where it left off</button>
                            </div>
                            <textarea id="hs-prompt-input" name="prompt" class="form-input hs-prompt-input" rows="2"
                                placeholder="Leave blank to start ready and idle with prior history loaded..."></textarea>
                        </div>

                        <div class="form-group">
                            <label for="hs-reason-input">Reason (optional)</label>
                            <input id="hs-reason-input" name="reason" type="text" class="form-input"
                                placeholder="e.g. quota exhausted, second opinion">
                        </div>

                        <label class="hs-force-row" id="hs-force-row" hidden>
                            <input type="checkbox" id="hs-force-checkbox" name="force">
                            <span>Stop the active turn and switch now. If the switch then fails, the session stays stopped with its history kept.</span>
                        </label>

                        <label class="hs-force-row" id="hs-missing-history-row" hidden>
                            <input type="checkbox" id="hs-missing-history-checkbox" name="allow_missing_history">
                            <span>Switch anyway: the new agent starts without the conversation that was not found</span>
                        </label>

                        <div id="hs-error-banner" class="hs-alert hs-alert-danger" hidden></div>
                    </div>

                    <div class="confirm-modal-actions harness-switch-actions">
                        <button type="button" class="confirm-modal-cancel hs-cancel-btn">Cancel</button>
                        <button type="submit" class="btn btn-primary hs-submit-btn">Switch Harness</button>
                    </div>
                </form>
            </div>
        `;

        this._overlay = overlay;
        document.body.appendChild(overlay);

        const backendSelect = overlay.querySelector('#hs-backend-select');
        const modelSlot = overlay.querySelector('#hs-model-effort-slot');
        const promptInput = overlay.querySelector('#hs-prompt-input');
        const chipContinue = overlay.querySelector('#hs-chip-continue');
        const reasonInput = overlay.querySelector('#hs-reason-input');
        const forceRow = overlay.querySelector('#hs-force-row');
        const forceCheckbox = overlay.querySelector('#hs-force-checkbox');
        const missingRow = overlay.querySelector('#hs-missing-history-row');
        const missingCheckbox = overlay.querySelector('#hs-missing-history-checkbox');
        const errorBanner = overlay.querySelector('#hs-error-banner');
        const submitBtn = overlay.querySelector('.hs-submit-btn');
        const form = overlay.querySelector('.harness-switch-form');

        const renderModelEffort = (backend) => {
            const harness = this._catalogHarnessFor(backend);
            if (!harness) {
                modelSlot.innerHTML = '';
                return;
            }
            const last = this._lastUsedRuntime(backend, sess.project_id, defaults);
            const modelHTML = window.app._modelPickerHTML
                ? window.app._modelPickerHTML('model', last.model, 'Global default', harness, {
                    backend,
                    allowDefault: true,
                    oneMillionVariants: backend === 'claude_code',
                })
                : `<input type="text" class="form-input" name="model" placeholder="Global default">`;
            const effortHTML = window.app._effortSelectHTML
                ? window.app._effortSelectHTML('effort', last.effort, harness, 'model', {
                    backend,
                    allowDefault: true,
                })
                : `<select class="form-select" name="effort"><option value="">Global default</option></select>`;
            modelSlot.innerHTML = `
                <div class="form-group">
                    <label>Model</label>
                    ${modelHTML}
                </div>
                <div class="form-group">
                    <label>Reasoning effort</label>
                    ${effortHTML}
                </div>
                ${last.model || last.effort ? `<div class="hs-last-used">Filled in from your last ${this._escapeHtml(this._backendLabel(backend))} session: Settings has no default for it.</div>` : ''}
            `;
            window.app.initModelPickers?.(modelSlot);
            window.app.initEffortSelects?.(modelSlot);
        };

        renderModelEffort(initialTarget);
        backendSelect.addEventListener('change', () => {
            errorBanner.hidden = true;
            renderModelEffort(backendSelect.value);
        });

        chipContinue.addEventListener('click', () => {
            promptInput.value = 'Continue from where the previous harness left off.';
            promptInput.focus();
        });

        overlay.querySelector('.hs-close-btn').addEventListener('click', () => this.close());
        overlay.querySelector('.hs-cancel-btn').addEventListener('click', () => this.close());
        overlay.addEventListener('click', (e) => {
            if (e.target === overlay) this.close();
        });

        const onEsc = (e) => {
            if (e.key === 'Escape' && this._overlay === overlay) {
                this.close();
                document.removeEventListener('keydown', onEsc);
            }
        };
        document.addEventListener('keydown', onEsc);

        form.addEventListener('submit', async (e) => {
            e.preventDefault();
            errorBanner.hidden = true;
            const targetBackend = backendSelect.value;
            const modelVal = (modelSlot.querySelector('[name="model"]')?.value || '').trim();
            const effortVal = (modelSlot.querySelector('[name="effort"]')?.value || '').trim();
            const promptVal = (promptInput.value || '').trim();
            const reasonVal = (reasonInput.value || '').trim();
            const forceVal = !!forceCheckbox.checked;

            const payload = { backend: targetBackend };
            if (modelVal) payload.model = modelVal;
            if (effortVal) payload.effort = effortVal;
            if (promptVal) payload.prompt = promptVal;
            if (reasonVal) payload.reason = reasonVal;
            if (forceVal) payload.force = true;
            if (missingCheckbox.checked) payload.allow_missing_history = true;

            submitBtn.disabled = true;
            const prevText = submitBtn.textContent;
            submitBtn.textContent = 'Switching…';

            try {
                const res = await window.app.api('POST', `/sessions/${encodeURIComponent(sessionId)}/switch-harness`, payload, { timeout: 120000 });
                this.close();
                document.removeEventListener('keydown', onEsc);

                const msgCount = res?.handoff?.included_messages ?? 0;
                const toName = this._backendLabel(res?.to?.backend || targetBackend);
                window.app.showToast?.('Harness switched', `Now running on ${toName} (${msgCount} msgs carried)`, 'success');
                for (const warning of (Array.isArray(res?.warnings) ? res.warnings : [])) {
                    window.app.showToast?.('Notice', warning, 'warning');
                }

                if (opts.openAfterSwitch && res?.session) {
                    window.app.openTerminal?.(res.session.id, res.session, res.session.name);
                } else {
                    window.terminalManager?.handleHarnessSwitched?.(sessionId, {
                        session_id: sessionId,
                        from: res?.from,
                        to: res?.to,
                        handoff: res?.handoff,
                        reason: reasonVal,
                        switched_at: new Date().toISOString(),
                    });
                }
            } catch (err) {
                const msg = err?.message || 'Harness switch failed';
                errorBanner.textContent = msg;
                errorBanner.hidden = false;
                if (err?.code === 'session_busy') forceRow.hidden = false;
                if (err?.code === 'history_not_found') missingRow.hidden = false;
            } finally {
                submitBtn.disabled = false;
                submitBtn.textContent = prevText;
            }
        });
    }
}

window.harnessSwitch = new HarnessSwitchModal();
