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

      document.querySelector('#hs-force-checkbox').checked = true;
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
    assert.equal(modalChecks.postCalls.length, 2);
    assert.equal(modalChecks.postCalls[1].payload.force, true);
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

    assert.deepEqual(consoleErrors, [], `browser console errors:\n${consoleErrors.join('\n')}`);
    console.log('Harness switch UI smoke passed (360px modal, disabled targets, 409 force, stitched reload)');
  } finally {
    await browser.close();
  }
}

main().catch(err => {
  console.error(err);
  process.exit(1);
});
