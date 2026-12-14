#!/usr/bin/env node

// Antigravity in the web UI: the project form (backend option, settings
// panel, backend_config), the slash palette and the structured view of an
// ACP session. Runs against a dev instance (OPENPOET_E2E_URL).

const assert = require('node:assert/strict');
const { chromium } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';

async function main() {
  const browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ viewport: { width: 1366, height: 900 } });
  const consoleErrors = [];
  page.on('console', msg => {
    if (msg.type() === 'error') consoleErrors.push(msg.text());
  });
  page.on('pageerror', err => consoleErrors.push(err.message));

  // No page render may make the server run agy: it signs in to the user's
  // Google account, so only the ↻ button (a user action) lists models.
  const agyModelRequests = [];
  page.on('request', req => {
    const url = req.url();
    if (url.includes('/models?') && url.includes('harness=antigravity') && url.includes('refresh=1')) agyModelRequests.push(url);
  });

  try {
    await page.goto(baseURL, { waitUntil: 'networkidle' });

    const form = await page.evaluate(async () => {
      const app = window.app;
      if (!app) return { ok: false, error: 'app missing' };
      app.showProjectModal({ name: 'agy-e2e', path: '/home/dev/app', type: 'local', backend: 'antigravity',
        backend_config: JSON.stringify({ runtime: 'cli', mode: 'plan', auth_method: 'gemini-api-key', agent: 'reviewer' }) });
      await new Promise(resolve => setTimeout(resolve, 300));
      const formEl = document.getElementById('project-form');
      if (!formEl) return { ok: false, error: 'project form missing' };
      const panel = document.getElementById('antigravity-backend-config');
      const option = formEl.querySelector('[name="backend"] option[value="antigravity"]');
      // ACP is the only runtime: no selector, and an older "cli" config saves as ACP.
      const runtimeSelect = !!formEl.querySelector('[name="antigravity_runtime"]');
      const config = JSON.parse(app._buildProjectBackendConfig(new FormData(formEl)));
      const tos = document.getElementById('antigravity-tos-notice');
      const tosLinks = tos ? [...tos.querySelectorAll('a')].map(a => a.href) : [];
      const catalog = await app._loadModelCatalog('antigravity');
      // Switching away hides the panel.
      formEl.querySelector('[name="backend"]').value = 'codex';
      app.onProjectBackendChange();
      const hiddenForCodex = panel.classList.contains('hidden');
      app.hideModal?.();
      const badge = app._renderProjectCard({ id: 1, name: 'p', path: '/home/dev/app', type: 'local', backend: 'antigravity', tags: [] });
      return { ok: true, hasOption: !!option, panelShown: !!panel, runtimeSelect, config, hiddenForCodex, badge,
        tosText: tos?.textContent || '', tosLinks, catalogBundled: !!catalog?.bundled, catalogSize: (catalog?.models || []).length,
        statusHint: app._catalogStatusHint(catalog) };
    });
    assert.equal(form.ok, true, form.error || 'form smoke failed');
    assert.equal(form.hasOption, true, 'backend select lacks Antigravity');
    assert.equal(form.panelShown, true, 'Antigravity settings panel missing');
    assert.equal(form.runtimeSelect, false, 'the Antigravity form must not offer a runtime choice');
    assert.equal(form.config.runtime, 'acp');
    assert.equal(form.config.mode, 'plan');
    assert.equal(form.config.auth_method, 'gemini-api-key');
    assert.equal(form.config.agent, 'reviewer');
    assert.ok(form.tosText.includes('TOS_VIOLATION') && form.tosText.includes('CLIProxyAPI'), `ToS notice: ${form.tosText}`);
    assert.ok(form.tosLinks.includes('https://antigravity.google.com/appeal'), 'ToS notice lacks the appeal link');
    assert.ok(form.tosLinks.includes('https://antigravity.google/terms'), 'ToS notice lacks the Terms link');
    assert.equal(form.catalogBundled, true, 'before a reload the Antigravity list is the bundled one');
    assert.ok(form.catalogSize > 0, 'the Antigravity model list must not be empty');
    assert.ok(form.statusHint.includes('press ↻'), `status hint: ${form.statusHint}`);
    assert.equal(form.config.enable_mcp, true);
    assert.equal(form.hiddenForCodex, true, 'panel stays visible for another backend');
    assert.ok(form.badge.includes('badge-antigravity'), 'project card lacks the Antigravity badge');

    const palette = await page.evaluate(async () => {
      const tm = window.terminalManager;
      if (!tm) return { ok: false, error: 'terminalManager missing' };
      const sessionId = 'agy-acp-e2e';
      const calls = [];
      const originalRequest = tm.requestCodexCommand.bind(tm);
      const originalSend = tm.sendInputToSession.bind(tm);
      const sent = [];
      tm.requestCodexCommand = async (_id, action, params = {}) => { calls.push({ action, params }); return {}; };
      tm.sendInputToSession = (_id, data) => sent.push(data);
      tm.terminals.set(sessionId, {
        backend: 'antigravity',
        harness: 'antigravity/acp',
        terminal: { focus() {} },
        ws: { readyState: WebSocket.OPEN, send() {} }
      });
      tm._codexState.set(sessionId, {
        backend: 'antigravity', mode: 'default',
        availableModes: [{ id: 'default', name: 'Default' }, { id: 'plan', name: 'Plan' }],
        availableCommands: [{ name: 'review', description: 'Review the diff' }, { name: 'explain', description: 'Explain', hint: 'topic' }]
      });
      tm.activeSessionId = sessionId;
      tm._knownInput.set(sessionId, '');

      const structured = tm.isCodexAppServerSession(sessionId);
      const cliStructured = (() => {
        tm.terminals.set('agy-cli-e2e', { backend: 'antigravity', harness: 'antigravity/cli' });
        const v = tm.isCodexAppServerSession('agy-cli-e2e');
        tm.terminals.delete('agy-cli-e2e');
        return v;
      })();

      const opened = tm.codexSlashPalette.handleData(sessionId, '/');
      const rootLabels = [...document.querySelectorAll('.codex-slash-label')].map(el => el.textContent);

      await tm.codexSlashPalette.openCommand('mode');
      const modeLabels = [...document.querySelectorAll('.codex-slash-label')].map(el => el.textContent);
      tm.codexSlashPalette.selected = modeLabels.indexOf('Plan');
      await tm.codexSlashPalette.activateSelected();

      tm.codexSlashPalette.openRoot(sessionId);
      tm.codexSlashPalette.selected = tm.codexSlashPalette.items.findIndex(i => i.id === 'agy:review');
      await tm.codexSlashPalette.activateSelected();

      tm.codexSlashPalette.openRoot(sessionId);
      tm.codexSlashPalette.selected = tm.codexSlashPalette.items.findIndex(i => i.id === 'agy:explain');
      await tm.codexSlashPalette.activateSelected();

      const sv = window.structuredView;
      let svLabel = '';
      if (sv?.showCodex) {
        sv.showCodex(sessionId);
        svLabel = document.querySelector(`#structured-view-${sessionId} .sv-mode-label`)?.textContent || '';
      }

      tm.codexSlashPalette.close();
      tm.terminals.delete(sessionId);
      tm._codexState.delete(sessionId);
      tm._knownInput.delete(sessionId);
      tm.requestCodexCommand = originalRequest;
      tm.sendInputToSession = originalSend;
      return { ok: true, structured, cliStructured, opened, rootLabels, modeLabels, calls, sent, svLabel };
    });
    assert.equal(palette.ok, true, palette.error || 'palette smoke failed');
    assert.equal(palette.structured, true, 'an ACP session must use the structured runner path');
    assert.equal(palette.cliStructured, true, 'an older antigravity/cli session runs over ACP too');
    assert.equal(palette.opened, true);
    for (const label of ['/help', '/status', '/model', '/mode', '/stop', '/review', '/explain']) {
      assert.ok(palette.rootLabels.includes(label), `missing ${label} in ${palette.rootLabels}`);
    }
    assert.ok(!palette.rootLabels.includes('/permissions'), 'Codex-only commands must not show for agy');
    assert.deepEqual(palette.modeLabels, ['Default', 'Plan']);
    assert.ok(palette.calls.some(c => c.action === 'mode/set' && c.params.mode === 'plan'), 'mode/set not dispatched');
    assert.ok(palette.calls.some(c => c.action === 'input/send' && c.params.text === '/review'), 'native command not sent');
    assert.deepEqual(palette.sent, ['/explain '], 'a command with an argument must be left on the input line');
    assert.equal(palette.svLabel, 'antigravity', 'structured view pill must name Antigravity');
    assert.deepEqual(agyModelRequests, [], 'a page render asked the server to run agy');
    assert.deepEqual(consoleErrors, [], `browser console errors:\n${consoleErrors.join('\n')}`);
    console.log('antigravity-ui-smoke: ok');
  } finally {
    await browser.close();
  }
}

main().catch(err => {
  console.error(err);
  process.exit(1);
});
