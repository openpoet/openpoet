#!/usr/bin/env node

const assert = require('node:assert/strict');
const { chromium } = require('playwright');

async function main() {
  const browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ viewport: { width: 360, height: 640 } });
  const consoleErrors = [];
  page.on('console', msg => {
    if (msg.type() === 'error') consoleErrors.push(msg.text());
  });
  page.on('pageerror', err => consoleErrors.push(err.message));

  try {
    await page.setContent(`
      <!doctype html>
      <html data-theme="tokyonight">
        <head>
          <meta charset="utf-8" />
          <meta name="viewport" content="width=device-width, initial-scale=1.0" />
        </head>
        <body>
          <button id="btn-switch-harness" class="btn-icon" title="Switch harness / model">Switch</button>
          <div id="terminal-containers-wrapper" style="position:relative;width:360px;height:400px;"></div>
          <div id="mobile-input-state" class="mobile-input-state"></div>
          <textarea id="mobile-terminal-input"></textarea>
          <button id="mobile-terminal-send" title="Send"></button>
        </body>
      </html>
    `);

    await page.addStyleTag({ path: 'web/static/css/app.css' });
    await page.addStyleTag({ path: 'web/static/css/structured-view.css' });
    await page.addStyleTag({ path: 'web/static/css/themes.css' });
    await page.addScriptTag({ path: 'web/static/js/structured-view.js' });
    await page.addScriptTag({ path: 'web/static/js/harness-switch.js' });

    const modalChecks = await page.evaluate(async () => {
      const sessionId = 'sess-ui-smoke-1';
      const requests = [];
      const toasts = [];
      let switchedCalls = 0;

      window.terminalManager = {
        activeSessionId: sessionId,
        terminals: new Map(),
        getSessionStatus: () => 'stopped',
        isAntigravityACPSession: () => true,
        handleHarnessSwitched: () => { switchedCalls += 1; },
      };

      let returnBusy = true;
      window.app = {
        showToast: (title, msg, level) => toasts.push({ title, msg, level }),
        _modelPickerHTML: (name) => `<select name="${name}" class="form-select"><option value="">Global default</option><option value="gemini-4-neon">gemini-4-neon</option></select>`,
        _effortSelectHTML: (name) => `<select name="${name}" class="form-select"><option value="">Global default</option><option value="high">high</option></select>`,
        api: async (method, path, payload) => {
          requests.push({ method, path, payload });
          if (method === 'GET' && path === `/sessions/${sessionId}`) {
            return { id: sessionId, backend: 'claude_code', model: 'claude-opus-4-6', effort: 'high', status: 'running' };
          }
          if (method === 'GET' && path === `/sessions/${sessionId}/segments`) {
            return { session_id: sessionId, segment_count: 2, segments: [] };
          }
          if (method === 'POST' && path === `/sessions/${sessionId}/switch-harness`) {
            if (returnBusy && !payload.force) {
              const err = new Error('session_busy: active turn in progress');
              err.status = 409;
              err.code = 'session_busy';
              throw err;
            }
            if (!payload.allow_missing_history) {
              const err = new Error('the conversation of its current agent was not found');
              err.status = 409;
              err.code = 'history_not_found';
              throw err;
            }
            return {
              session: { id: sessionId, backend: payload.backend, model: payload.model || 'gemini-4-neon' },
              from: { seq: 2, backend: 'claude_code', model: 'claude-opus-4-6' },
              to: { seq: 3, backend: payload.backend, model: payload.model || 'gemini-4-neon' },
              handoff: { included_messages: 4 },
            };
          }
          throw new Error(`unexpected api call: ${method} ${path}`);
        },
      };

      await window.harnessSwitch.open(sessionId);

      // Item 14: verify supported vs disabled targets in dropdown and explanatory hint.
      const options = Array.from(document.querySelectorAll('#hs-backend-select option')).map(o => ({
        value: o.value,
        disabled: o.disabled,
      }));
      const hintText = document.querySelector('.hs-backend-hint')?.textContent?.trim() || '';

      // Item 18: verify Cancel and Switch Harness buttons are fully inside the 360x640 viewport.
      const cancelRect = document.querySelector('.hs-cancel-btn').getBoundingClientRect();
      const submitRect = document.querySelector('.hs-submit-btn').getBoundingClientRect();
      const modalRect = document.querySelector('.harness-switch-modal').getBoundingClientRect();

      // Test 409 busy guard -> reveals #hs-force-row -> force submit succeeds.
      document.querySelector('.hs-submit-btn').click();
      await new Promise(r => setTimeout(r, 30));
      const forceHiddenAfter409 = document.querySelector('#hs-force-row').hidden;
      const errTextAfter409 = document.querySelector('#hs-error-banner').textContent.trim();

      const missingHiddenAfterBusy = document.querySelector('#hs-missing-history-row').hidden;

      document.querySelector('#hs-force-checkbox').checked = true;
      document.querySelector('.hs-submit-btn').click();
      await new Promise(r => setTimeout(r, 30));

      // A conversation that was not found needs its own confirmation: force is
      // not consent to losing the history.
      const missingHiddenAfter409 = document.querySelector('#hs-missing-history-row').hidden;
      document.querySelector('#hs-missing-history-checkbox').checked = true;
      document.querySelector('.hs-submit-btn').click();
      await new Promise(r => setTimeout(r, 30));
      const modalClosedAfterForce = !document.querySelector('.harness-switch-overlay');

      return {
        options,
        hintText,
        cancelRect: { left: cancelRect.left, right: cancelRect.right, top: cancelRect.top, bottom: cancelRect.bottom, width: cancelRect.width, height: cancelRect.height },
        submitRect: { left: submitRect.left, right: submitRect.right, top: submitRect.top, bottom: submitRect.bottom, width: submitRect.width, height: submitRect.height },
        modalRect: { left: modalRect.left, right: modalRect.right, top: modalRect.top, bottom: modalRect.bottom },
        forceHiddenAfter409,
        missingHiddenAfterBusy,
        missingHiddenAfter409,
        errTextAfter409,
        modalClosedAfterForce,
        switchedCalls,
        postCalls: requests.filter(r => r.method === 'POST'),
        toasts,
      };
    });

    // Item 14 assertions
    const byVal = Object.fromEntries(modalChecks.options.map(o => [o.value, o.disabled]));
    assert.equal(byVal.claude_code, false, 'claude_code must be enabled');
    assert.equal(byVal.antigravity, false, 'antigravity must be enabled');
    assert.equal(byVal.codex, false, 'codex must be enabled');
    assert.equal(byVal.opencode, true, 'opencode must be disabled');
    assert.equal(byVal.copilot, true, 'copilot must be disabled');
    assert.equal(byVal.acp, true, 'acp must be disabled');
    assert.match(modalChecks.hintText, /OpenCode.*Copilot.*ACP/i, 'disabled target explanation missing');

    // Item 18 assertions at 360x640 (Cancel and Submit both fully inside viewport)
    for (const [name, rect] of [['Cancel', modalChecks.cancelRect], ['Switch Harness', modalChecks.submitRect]]) {
      assert.ok(rect.left >= 0, `${name} clipped on left: ${JSON.stringify(rect)}`);
      assert.ok(rect.right <= 360, `${name} clipped on right at 360px: ${JSON.stringify(rect)}`);
      assert.ok(rect.top >= 0, `${name} clipped on top: ${JSON.stringify(rect)}`);
      assert.ok(rect.bottom <= 640, `${name} clipped on bottom at 360x640: ${JSON.stringify(rect)}`);
      assert.ok(rect.width >= 60 && rect.height >= 24, `${name} collapsed: ${JSON.stringify(rect)}`);
    }

    // Check tightest phone height too: 360x568
    await page.setViewportSize({ width: 360, height: 568 });
    const tightCancel = await page.evaluate(async () => {
      await window.harnessSwitch.open('sess-ui-smoke-1');
      const r = document.querySelector('.hs-cancel-btn').getBoundingClientRect();
      window.harnessSwitch.close();
      return { left: r.left, right: r.right, top: r.top, bottom: r.bottom };
    });
    assert.ok(tightCancel.left >= 0 && tightCancel.right <= 360 && tightCancel.top >= 0 && tightCancel.bottom <= 568,
      `Cancel clipped at 360x568: ${JSON.stringify(tightCancel)}`);

    // 409 busy -> force retry assertions
    assert.equal(modalChecks.forceHiddenAfter409, false, '409 busy must reveal force checkbox');
    assert.match(modalChecks.errTextAfter409, /session_busy/i);
    assert.equal(modalChecks.modalClosedAfterForce, true, 'modal should close after forced switch');
    assert.equal(modalChecks.missingHiddenAfterBusy, true, 'busy must not offer to drop the history');
    assert.equal(modalChecks.missingHiddenAfter409, false, 'history_not_found must reveal its own checkbox');
    assert.equal(modalChecks.postCalls.length, 3);
    assert.equal(modalChecks.postCalls[1].payload.force, true);
    assert.equal(modalChecks.postCalls[1].payload.allow_missing_history, undefined);
    assert.equal(modalChecks.postCalls[2].payload.allow_missing_history, true);
    assert.equal(modalChecks.switchedCalls, 1);

    // Item 13 + continuous timeline assertions:
    // 1) handleSourceChange({replaying: false}) reloads stitched /events and keeps prior segment + divider.
    // 2) loadPriorSegments + loadCodexTranscriptSnapshot renders prior segment + divider above live Antigravity events.
    const timelineChecks = await page.evaluate(async () => {
      const sv = window.structuredView;
      const sid = 'sess-timeline-smoke';
      const stitchedEvents = [
        {
          type: 'user',
          uuid: 'seg1-u1',
          timestamp: '2026-12-30T10:00:00Z',
          message: { role: 'user', content_blocks: [{ type: 'text', text: 'PRIOR_SEG1_PROMPT' }] },
        },
        {
          type: 'assistant',
          uuid: 'seg1-a1',
          timestamp: '2026-12-30T10:01:00Z',
          message: { role: 'assistant', model: 'claude-opus-4-6', stop_reason: 'end_turn', content_blocks: [{ type: 'text', text: 'PRIOR_SEG1_REPLY' }] },
        },
        {
          type: 'harness_switch',
          uuid: 'harness-switch-2',
          timestamp: '2026-12-30T10:02:00Z',
          harness_switch: {
            seq: 2,
            from_backend: 'claude_code',
            from_model: 'claude-opus-4-6',
            to_backend: 'antigravity',
            to_model: 'gemini-4-neon',
            handoff_messages: 2,
          },
        },
        {
          type: 'user',
          uuid: 'seg2-u1',
          timestamp: '2026-12-30T10:03:00Z',
          message: { role: 'user', content_blocks: [{ type: 'text', text: 'ACTIVE_SEG2_PROMPT' }] },
        },
      ];

      let fetchCount = 0;
      const origFetch = window.fetch;
      window.fetch = async (url) => {
        if (String(url).includes(`/api/sessions/${sid}/events`)) {
          fetchCount += 1;
          return { ok: true, json: async () => stitchedEvents };
        }
        return origFetch(url);
      };

      const view = sv.createView(sid);
      sv.show(sid);
      await new Promise(r => setTimeout(r, 30));

      // Simulate Claude /clear, /resume, or Claude->Claude source change (replaying: false).
      sv.handleSourceChange(sid, { replaying: false });
      await new Promise(r => setTimeout(r, 30));
      const claudeHtml = view.messagesEl.innerHTML;
      const claudeDividerCount = view.messagesEl.querySelectorAll('.sv-harness-switch-divider').length;

      // Simulate structured runner (Antigravity/Codex) reload with prior segments + active transcript.
      await sv.loadPriorSegments(sid);
      sv.loadCodexTranscriptSnapshot(sid, {
        events: [
          { id: 1, kind: 'assistant', text: 'LIVE_AGY_REPLY', created_at: '2026-12-30T10:04:00Z' },
        ],
      });
      const agyHtml = view.messagesEl.innerHTML;
      const agyDividerCount = view.messagesEl.querySelectorAll('.sv-harness-switch-divider').length;

      window.fetch = origFetch;
      sv.dispose(sid);
      return { fetchCount, claudeHtml, claudeDividerCount, agyHtml, agyDividerCount };
    });

    assert.ok(timelineChecks.fetchCount >= 2, 'handleSourceChange must reload stitched /events');
    assert.equal(timelineChecks.claudeDividerCount, 1,
      `harness_switch divider must survive source change; html=${timelineChecks.claudeHtml}; errors=${JSON.stringify(consoleErrors)}`);
    assert.ok(timelineChecks.claudeHtml.includes('PRIOR_SEG1_PROMPT'), 'prior segment prompt lost on source change');
    assert.ok(timelineChecks.claudeHtml.includes('ACTIVE_SEG2_PROMPT'), 'active segment prompt missing after reload');

    assert.equal(timelineChecks.agyDividerCount, 1, 'harness_switch divider missing in structured Antigravity/Codex reload');
    assert.ok(timelineChecks.agyHtml.includes('PRIOR_SEG1_PROMPT'), 'prior segment missing above Antigravity snapshot');
    assert.ok(timelineChecks.agyHtml.includes('LIVE_AGY_REPLY'), 'live Antigravity snapshot missing below divider');
    assert.ok(timelineChecks.agyHtml.indexOf('PRIOR_SEG1_PROMPT') < timelineChecks.agyHtml.indexOf('LIVE_AGY_REPLY'),
      'prior segment must render chronologically before live Antigravity events');

    // Text written while the session switches harnesses is never lost: blocked
    // in the page, and put back when the server refuses what was on its way.
    await page.setViewportSize({ width: 360, height: 640 });
    await page.addScriptTag({ path: 'web/static/js/terminal.js' });
    assert.deepEqual(consoleErrors, [], `browser console errors:\n${consoleErrors.join('\n')}`);
    // Only its methods are used: starting the whole app needs a server, and
    // about:blank has neither storage nor cookies.
    await page.addScriptTag({ path: 'web/static/js/app.js' });
    await page.waitForTimeout(50);
    consoleErrors.length = 0;
    const inputChecks = await page.evaluate(async () => {
      const sid = 'sess-input-smoke';
      const wait = ms => new Promise(r => setTimeout(r, ms));
      const sent = [];
      const toasts = [];
      const tm = new TerminalManager();
      window.terminalManager = tm;
      tm.activeSessionId = sid;
      tm.terminals.set(sid, { backend: 'claude_code', ws: { readyState: WebSocket.OPEN, send: raw => sent.push(JSON.parse(raw)) } });
      const app = Object.create(OpenPoet.prototype);
      app.showToast = (title, message, level) => toasts.push({ title, message, level });
      window.app = app;
      app.setupMobileTerminalInput();
      const bar = document.getElementById('mobile-terminal-input');
      const type = async (text) => { bar.value = text; bar.dispatchEvent(new Event('input')); await wait(10); };
      const take = () => sent.splice(0).map(m => `${m.type}:${m.type === 'complex_edit' ? `${m.data.backspaces}/${m.data.text}` : m.data}`);
      const out = {};

      await type('before');
      out.synced = take();

      // Mobile bar: typing and Enter during the switch keep the text.
      tm.setSessionSwitching(sid, true);
      await type('before after');
      app.sendMobileTerminalInput();
      out.duringSwitch = { sent: take(), bar: bar.value, toasts: toasts.length, level: toasts[0]?.level };

      // The old agent stays (failed switch): only the difference follows.
      tm.setSessionSwitching(sid, false);
      await wait(10);
      out.afterFailedSwitch = take();

      // The new agent's prompt is empty: the whole text goes with Enter.
      tm.setSessionSwitching(sid, true);
      await type('before after more');
      await tm.handleHarnessSwitched(sid, { to: { backend: 'claude_code', model: 'x' } });
      app.sendMobileTerminalInput();
      out.stillSwitching = { sent: take(), bar: bar.value };
      tm._switchingSessions.delete(sid);
      app.sendMobileTerminalInput();
      out.afterSwitch = { sent: take(), bar: bar.value };

      // Refused by the server after it left the page.
      await type('late text');
      app.sendMobileTerminalInput();
      const enter = sent.at(-1);
      take();
      out.barAfterSend = bar.value;
      tm.handleInputRejected(sid, { id: enter.id, kind: 'input', text: '\r', code: 'session_switching', message: 'not sent' });
      out.barAfterRejectedEnter = bar.value;
      bar.value = '';
      tm.handleInputRejected(sid, { kind: 'submit_line', text: 'rejected line', message: 'not sent' });
      out.barAfterRejectedLine = bar.value;

      // Refused in part, with the same agent still there afterwards: the bar
      // comes back knowing what the agent has, and sending again completes it.
      const refuse = (msg, extra) => tm.handleInputRejected(sid, {
        id: msg.id, kind: msg.type, text: msg.type === 'complex_edit' ? msg.data.text : msg.data, message: 'not sent', ...extra,
      });
      const reset = () => { bar.value = ''; bar._lastSyncedValue = ''; tm._knownInput.set(sid, ''); sent.length = 0; };
      const again = () => {
        const state = { bar: bar.value, synced: bar._lastSyncedValue };
        app.sendMobileTerminalInput();
        return { ...state, sent: take() };
      };
      reset();
      await type('accepted');
      app.sendMobileTerminalInput();
      take();
      await type('next');
      refuse(sent.splice(0)[0]);
      out.consecutive = again();

      reset();
      await type('old edit');
      const oldEdit = sent.splice(0)[0];
      await tm.handleHarnessSwitched(sid, { to: { backend: 'claude_code', model: 'fresh' } });
      bar.value = 'accepted after switch';
      app.sendMobileTerminalInput();
      out.crossing = take();
      refuse(oldEdit);
      out.afterOldEdit = bar.value;

      out.partial = {};

      reset();
      await type('first');
      await type('first second');
      app.sendMobileTerminalInput();
      let msgs = sent.splice(0);
      refuse(msgs[1]); refuse(msgs[2]);
      out.partial.textAndEnter = again();

      reset();
      await type('first');
      await type('first second');
      app.sendMobileTerminalInput();
      msgs = sent.splice(0);
      refuse(msgs[1]); // its Enter went in: the agent has an empty prompt
      out.partial.onlyText = again();

      reset();
      await type('first');
      app.sendMobileTerminalInput();
      msgs = sent.splice(0);
      refuse(msgs[1]);
      out.partial.onlyEnter = again();

      reset();
      await type('abcd');
      await type('abXY'); // an edit: two characters erased, two typed
      app.sendMobileTerminalInput();
      msgs = sent.splice(0);
      refuse(msgs[1], { erased: true }); refuse(msgs[2]);
      out.partial.editCutAfterErasing = again();

      // Not sent with Enter yet: the bar was never cleared and just resyncs.
      reset();
      await type('one');
      await type('one two');
      msgs = sent.splice(0);
      refuse(msgs[1]);
      await type('one two three');
      out.partial.stillTyping = take();

      bar.value = '';
      bar._lastSyncedValue = '';
      window.__takeInput = take;
      return out;
    });
    // The end of a switch may never reach the page: the tab was closed, the
    // connection dropped, or the switch failed and ended the session. None of
    // them may leave the session refusing what the user types.
    const releaseChecks = await page.evaluate(async () => {
      const wait = ms => new Promise(r => setTimeout(r, ms));
      const sockets = [];
      const real = { WebSocket: window.WebSocket, fetch: window.fetch, tm: window.terminalManager };
      class FakeSocket {
        constructor() { this.readyState = 1; this.sent = []; sockets.push(this); }
        send(raw) { this.sent.push(JSON.parse(raw)); }
        close() { this.readyState = 3; }
        receive(type, data) { return this.onmessage({ data: JSON.stringify({ type, data }) }); }
      }
      FakeSocket.OPEN = 1;
      window.WebSocket = FakeSocket;
      window.fetch = async () => ({ ok: false, status: 404 });
      window.Terminal = class {
        constructor() { this.cols = 80; this.rows = 24; this.buffer = { active: { baseY: 0, viewportY: 0 } }; }
        loadAddon() {} open() {} write() {} writeln() {} scrollToBottom() {} scrollLines() {} focus() {} dispose() {} refresh() {} resize() {}
        onData() {} onResize() {} onScroll() {} onWriteParsed() {} onSelectionChange() {} attachCustomKeyEventHandler() {}
      };
      window.FitAddon = { FitAddon: class { fit() {} proposeDimensions() { return { cols: 80, rows: 24 }; } } };
      window.WebLinksAddon = { WebLinksAddon: class {} };
      window.app._isRemoteSession = () => false;
      const tm = window.terminalManager = new TerminalManager();
      const out = {};
      const sid = 'sess-release-smoke';
      const last = () => sockets[sockets.length - 1];
      const switching = () => last().receive('session_switching', { active: true });
      const goes = () => { last().sent.length = 0; return tm.submitTerminalLine(sid, 'typed') && last().sent.length > 0; };

      await tm.connect(sid, 'release', { backend: 'claude_code' });
      await switching();
      out.blockedDuringSwitch = !goes();
      tm.disconnect(sid);
      out.keptAfterClose = tm._switchingSessions.has(sid);

      tm._switchingSessions.add(sid);
      await tm.connect(sid, 'release', { backend: 'claude_code' });
      out.goesAfterOpen = goes();

      out.goesAfterStatus = {};
      for (const status of ['stopped', 'error', 'completed']) {
        await switching();
        await last().receive('session_status', { status });
        out.goesAfterStatus[status] = goes();
      }

      // Same thing on the socket of a reconnection, which has its own handler.
      const before = sockets.length;
      last().onclose();
      for (let i = 0; i < 40 && sockets.length === before; i++) await wait(100);
      out.reconnected = sockets.length > before;
      await last().onopen();
      out.goesAfterReconnect = {};
      for (const status of ['stopped', 'error', 'completed']) {
        await switching();
        await last().receive('session_status', { status });
        out.goesAfterReconnect[status] = goes();
      }

      // The refusal of an Enter may arrive after the new agent took over: its
      // prompt is empty, so sending again has to carry the text.
      const bar = document.getElementById('mobile-terminal-input');
      tm.activeSessionId = sid;
      tm._switchingSessions.delete(sid);
      bar.value = '';
      bar._lastSyncedValue = '';
      bar.value = bar._lastSyncedValue = 'written before';
      window.app.sendMobileTerminalInput();
      const enter = last().sent.at(-1);
      await tm.handleHarnessSwitched(sid, { to: { backend: 'claude_code', model: 'y' } });
      tm.handleInputRejected(sid, { id: enter.id, kind: 'input', text: '\r', message: 'not sent' });
      out.barAfterLateRejection = bar.value;
      last().sent.length = 0;
      window.app.sendMobileTerminalInput();
      out.resent = last().sent.map(m => `${m.type}:${m.data}`);

      tm.disconnect(sid);
      bar.value = '';
      bar._lastSyncedValue = '';
      window.WebSocket = real.WebSocket;
      window.fetch = real.fetch;
      window.terminalManager = real.tm;
      return out;
    });
    const allGo = { stopped: true, error: true, completed: true };
    assert.deepEqual(releaseChecks, {
      blockedDuringSwitch: true,
      keptAfterClose: false,
      goesAfterOpen: true,
      goesAfterStatus: allGo,
      reconnected: true,
      goesAfterReconnect: allGo,
      barAfterLateRejection: 'written before',
      resent: ['submit_line:written before'],
    });

    await page.setViewportSize({ width: 1024, height: 700 });
    const svChecks = await page.evaluate(() => {
      const sid = 'sess-input-smoke';
      const tm = window.terminalManager;
      const take = window.__takeInput;
      const out = {};
      const view = window.structuredView.createView(sid);
      tm.structuredViewActive.set(sid, true);
      tm.setSessionSwitching(sid, true);
      view.textarea.value = 'structured text';
      out.svSent = view.sendToTerminal();
      out.svDuring = { sent: take(), text: view.textarea.value };
      tm.setSessionSwitching(sid, false);
      take();
      out.svSentAfter = view.sendToTerminal();
      out.svAfter = { sent: take(), text: view.textarea.value, cards: view.messagesEl.querySelectorAll('.sv-optimistic').length };
      tm.handleInputRejected(sid, { kind: 'submit_line', text: 'structured text', message: 'not sent' });
      out.svRejected = { text: view.textarea.value, cards: view.messagesEl.querySelectorAll('.sv-optimistic').length };
      return out;
    });
    assert.deepEqual(inputChecks.synced, ['input:before']);
    assert.deepEqual(inputChecks.duringSwitch, { sent: [], bar: 'before after', toasts: 1, level: 'warning' });
    assert.deepEqual(inputChecks.afterFailedSwitch, ['input: after']);
    assert.deepEqual(inputChecks.stillSwitching, { sent: [], bar: 'before after more' });
    assert.deepEqual(inputChecks.afterSwitch, { sent: ['submit_line:before after more'], bar: '' });
    assert.equal(inputChecks.barAfterSend, '');
    assert.equal(inputChecks.barAfterRejectedEnter, 'late text');
    assert.equal(inputChecks.barAfterRejectedLine, 'rejected line');
    assert.deepEqual(inputChecks.consecutive, { bar: 'next', synced: '', sent: ['submit_line:next'] });
    assert.deepEqual(inputChecks.crossing, ['submit_line:accepted after switch']);
    assert.equal(inputChecks.afterOldEdit, '');
    assert.deepEqual(inputChecks.partial, {
      textAndEnter: { bar: 'first second', synced: 'first', sent: ['complex_edit:5/', 'submit_line:first second'] },
      onlyText: { bar: 'first second', synced: '', sent: ['submit_line:first second'] },
      onlyEnter: { bar: 'first', synced: 'first', sent: ['input:\r'] },
      editCutAfterErasing: { bar: 'abXY', synced: 'ab', sent: ['complex_edit:2/', 'submit_line:abXY'] },
      stillTyping: ['input: two three'],
    });
    assert.equal(svChecks.svSent, false);
    assert.deepEqual(svChecks.svDuring, { sent: [], text: 'structured text' });
    assert.equal(svChecks.svSentAfter, true);
    assert.deepEqual(svChecks.svAfter, { sent: ['submit_line:structured text'], text: '', cards: 1 });
    assert.deepEqual(svChecks.svRejected, { text: 'structured text', cards: 0 });

    assert.deepEqual(consoleErrors, [], `browser console errors:\n${consoleErrors.join('\n')}`);
    console.log('Harness switch UI smoke passed (360px modal, disabled targets, 409 force, missing history, stitched reload, input kept during a switch)');
  } finally {
    await browser.close();
  }
}

main().catch(err => {
  console.error(err);
  process.exit(1);
});
