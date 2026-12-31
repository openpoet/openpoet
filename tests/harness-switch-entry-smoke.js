#!/usr/bin/env node

// Where a person finds the harness switch, on the real page markup and styles:
// the button of the session bar, the task detail and the task list of Start
// Session. And the form it opens must be one that can be submitted as it is.

const assert = require('node:assert/strict');
const fs = require('node:fs');
const { chromium } = require('playwright');

const markup = fs.readFileSync('web/templates/index.html', 'utf8')
  .replace(/<script\b[\s\S]*?<\/script>/g, '')
  .replace(/<link\b[^>]*>/g, '');

async function open(browser, width, height) {
  const phone = width < 768;
  const page = await browser.newPage({ viewport: { width, height }, isMobile: phone, hasTouch: phone });
  await page.setContent(markup);
  for (const css of ['app', 'mobile', 'themes']) await page.addStyleTag({ path: `web/static/css/${css}.css` });
  for (const js of ['doc-viewer', 'app', 'harness-switch']) await page.addScriptTag({ path: `web/static/js/${js}.js` });
  await page.evaluate(() => {
    window.docViewer = new DocViewer();
    // Only its methods are used: starting the whole app needs a server.
    const app = Object.create(OpenPoet.prototype);
    window.posts = [];
    window.settings = { default_model_claude_code: 'claude-opus-4-6', default_effort_claude_code: 'high' };
    Object.assign(app, {
      projects: [{ id: 1, backend: 'claude_code', backend_config: '{}' }],
      sessions: [
        { backend: 'antigravity', status: 'running', model: 'other-project', effort: 'low', project_id: 2, start_time: '2026-12-31T10:00:00Z' },
        { backend: 'antigravity', status: 'stopped', model: 'older', effort: 'low', project_id: 1, start_time: '2026-12-01T10:00:00Z' },
        { backend: 'antigravity', status: 'stopped', model: 'gemini-4-neon', effort: 'xhigh', project_id: 1, start_time: '2026-12-30T10:00:00Z' },
        { backend: 'antigravity', status: 'error', model: 'never-started', effort: 'max', project_id: 1, start_time: '2026-12-31T11:00:00Z' },
        { backend: 'antigravity', status: 'running', model: 'unknown', effort: 'max', project_id: 1, start_time: '2026-12-31T12:00:00Z' },
      ],
      _taskDetailIcons: {}, // set by the constructor
      showToast() {}, openTerminal(id) { window.opened = id; },
      api: async (method, path, body) => {
        if (method === 'POST') { posts.push({ path, body }); return { session: { id: 'sess-1' }, to: {}, handoff: {} }; }
        if (path === '/config/settings') return window.settings;
        if (path.startsWith('/models')) return { models: [{ id: 'gemini-4-neon', label: 'Neon', efforts: ['high', 'xhigh'] }] };
        if (path.endsWith('/segments')) return { segment_count: 1 };
        if (path.endsWith('/session-summary')) return [{ task_id: 7, active_count: 0, stopped_count: 1, latest_stopped_session: 'sess-1' }];
        if (path.includes('/tasks')) return [{ id: 7, title: 'A task', status: 'in_progress', project_id: 1 }];
        return { id: 'sess-1', project_id: 1, backend: 'claude_code', model: 'claude-opus-4-6', status: 'stopped' };
      },
    });
    window.app = app;
    window.terminalManager = { activeSessionId: 'sess-1', handleHarnessSwitched() {} };
  });
  return page;
}

const form = page => page.evaluate(() => ({
  model: document.querySelector('.harness-switch-modal [name="model"]').value,
  effort: document.querySelector('.harness-switch-modal [name="effort"]').value,
  note: document.querySelector('.hs-last-used')?.textContent || '',
}));

async function main() {
  const browser = await chromium.launch({ headless: true });
  try {
    for (const [width, height] of [[1366, 768], [390, 844], [360, 640]]) {
      const page = await open(browser, width, height);
      const at = `at ${width}px`;

      // The button of the session bar is on screen and nothing covers it.
      await page.evaluate(() => {
        document.querySelectorAll('.view').forEach(v => v.classList.remove('active'));
        document.getElementById('view-terminal').classList.add('active');
      });
      const button = await page.evaluate(() => {
        const el = document.getElementById('btn-switch-harness');
        const r = el.getBoundingClientRect();
        const top = document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2);
        return { left: r.left, right: r.right, width: r.width, height: r.height, reachable: el.contains(top), title: el.title };
      });
      assert.ok(button.reachable && button.left >= 0 && button.right <= width, `switch button not reachable ${at}: ${JSON.stringify(button)}`);
      assert.ok(button.width >= 32 && button.height >= 32, `switch button too small ${at}`);
      assert.ok(button.title, 'switch button needs a title');

      // Two clicks switch, even when Settings has no default for the target.
      await page.click('#btn-switch-harness');
      await page.waitForSelector('.harness-switch-modal');
      await page.waitForTimeout(50);
      let shown = await form(page);
      assert.deepEqual([shown.model, shown.effort], ['gemini-4-neon', 'xhigh'], `last used runtime ${at}`);
      assert.match(shown.note, /last Antigravity/);
      await page.click('.hs-submit-btn');
      await page.waitForSelector('.harness-switch-modal', { state: 'detached' });
      const sent = await page.evaluate(() => posts.splice(0));
      assert.equal(sent[0].path, '/sessions/sess-1/switch-harness');
      assert.deepEqual([sent[0].body.model, sent[0].body.effort], ['gemini-4-neon', 'xhigh']);

      // A stopped session in the task list of Start Session.
      await page.evaluate(() => { window.app.startSession(1); });
      const entry = page.locator('.task-select-switch');
      await entry.waitFor();
      const box = await entry.boundingBox();
      assert.ok(box.x >= 0 && box.x + box.width <= width, `task list entry clipped ${at}: ${JSON.stringify(box)}`);
      await entry.click();
      await page.waitForSelector('.harness-switch-modal');
      assert.equal(await page.locator('#task-select-modal').isVisible(), false, 'the task list must close');
      await page.click('.hs-submit-btn');
      await page.waitForFunction(() => window.opened === 'sess-1');
      assert.equal((await page.evaluate(() => posts.splice(0))).length, 1, 'only the switch is requested, not a reopen');

      // The task detail, in the real document viewer.
      const detail = page.locator('#doc-review-footer button[title^="Switch Harness"]');
      const showDetail = sessions => page.evaluate((list) => {
        window.app._openTaskDetail({ task: { id: 7, title: 'A task', status: 'in_progress' }, history: [], projectId: 1, taskId: 7, sessions: list }, '');
      }, sessions);
      await showDetail([]);
      assert.equal(await detail.count(), 0, 'no session, nothing to switch');
      await page.evaluate(() => { window.docViewer.close(); window.opened = null; });
      await showDetail([{ id: 'sess-1', status: 'stopped' }]);
      const inDetail = await detail.evaluate(el => {
        const r = el.getBoundingClientRect();
        return { left: r.left, right: r.right, reachable: el.contains(document.elementFromPoint(r.x + r.width / 2, r.y + r.height / 2)) };
      });
      assert.ok(inDetail.reachable && inDetail.left >= 0 && inDetail.right <= width, `task detail entry not reachable ${at}: ${JSON.stringify(inDetail)}`);
      await detail.click();
      await page.waitForSelector('.harness-switch-modal');
      assert.equal(await page.locator('#doc-review-overlay').isVisible(), false, 'the task detail must close');
      await page.click('.hs-submit-btn');
      await page.waitForFunction(() => window.opened === 'sess-1');
      await page.close();
    }

    const page = await open(browser, 1366, 768);
    // What Settings or the project already gives is left as the default.
    await page.evaluate(async () => {
      Object.assign(settings, { default_model_antigravity: 'gemini-4-neon', default_effort_antigravity: 'high' });
      await harnessSwitch.open('sess-1');
    });
    assert.deepEqual(await form(page), { model: '', effort: '', note: '' });
    await page.evaluate(async () => {
      delete settings.default_model_antigravity;
      window.app.projects[0] = { id: 1, backend: 'antigravity', backend_config: '{"model":"older"}' };
      delete settings.default_effort_antigravity;
      await harnessSwitch.open('sess-1');
    });
    const partial = await form(page);
    assert.deepEqual([partial.model, partial.effort], ['', 'low'], 'only the missing effort, from a session with the same model');
    // Only the model is missing: a session without its own effort still tells it.
    await page.evaluate(async () => {
      window.app.projects[0].backend_config = '{"effort":"high"}';
      window.app.sessions = [{ backend: 'antigravity', status: 'stopped', model: 'gemini-4-neon', effort: '', project_id: 1, start_time: '2026-12-30T10:00:00Z' }];
      await harnessSwitch.open('sess-1');
    });
    const onlyModel = await form(page);
    assert.deepEqual([onlyModel.model, onlyModel.effort], ['gemini-4-neon', '']);
    // Nothing ran there before: the form says so instead of inventing a model.
    await page.evaluate(async () => {
      window.app.projects[0] = { id: 1, backend: 'claude_code', backend_config: '{}' };
      window.app.sessions = [];
      await harnessSwitch.open('sess-1');
    });
    assert.deepEqual(await form(page), { model: '', effort: '', note: '' });
    await page.evaluate(() => harnessSwitch.close());

  } finally {
    await browser.close();
  }
  console.log('harness switch entry smoke passed');
}

main().catch(error => {
  console.error(error);
  process.exit(1);
});
