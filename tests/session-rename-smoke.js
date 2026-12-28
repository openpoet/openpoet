#!/usr/bin/env node

// Renaming a session from its card, its tab and the mobile list, returning to
// the automatic name, and showing a name that changed on the server.
//
// The page comes from the dev server; app.js, terminal.js and app.css are
// served from this working tree and the session API is mocked, so the test
// needs no real sessions and checks the code under review.

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';
const STATIC = path.resolve(__dirname, '..', 'web', 'static');
const ID = '00000000-0000-4000-8000-000000000001';

async function open(browser, viewport, hasTouch) {
  const context = await browser.newContext({ viewport, hasTouch, isMobile: hasTouch, serviceWorkers: 'block' });
  const page = await context.newPage();
  const errors = [];
  // The init scripts below also run in the page's sandboxed, empty preview frames.
  page.on('pageerror', err => { if (!/is sandboxed/.test(err.message)) errors.push(err.message); });
  const state = { name: 'Site · 24/12 15:15', source: 'clock', locked: false, automatic_name: 'Site · 24/12 15:15', posts: [] };
  const row = () => ({
    id: ID, project_id: 1, status: 'running', pid: 0, start_time: new Date().toISOString(), name: state.name,
    task_id: { Int64: 0, Valid: false }, last_activity_at: { Time: new Date().toISOString(), Valid: true },
    plan_content: '', backend: 'claude_code', model: '', effort: '', requested_model: '',
  });
  const json = (route, body, status = 200) => route.fulfill({ status, contentType: 'application/json', body: JSON.stringify(body) });

  await page.route(/\/static\/(js\/(app|terminal)\.js|css\/app\.css)(\?.*)?$/, route => {
    const file = new URL(route.request().url()).pathname.replace('/static/', '');
    route.fulfill({ status: 200, contentType: file.endsWith('.css') ? 'text/css' : 'application/javascript', body: fs.readFileSync(path.join(STATIC, file), 'utf8') });
  });
  await page.route(/\/api\/sessions(\?.*)?$/, route => json(route, [row()]));
  await page.route(/\/api\/sessions\/active-details$/, route => json(route, [{ ...row(), project_name: 'Site', project_type: 'local', execution_mode: 'idle' }]));
  await page.route(/\/api\/sessions\/[0-9a-f-]{36}\/(tools|documents|events)(\?.*)?$/, route => json(route, []));
  await page.route(/\/api\/sessions\/[0-9a-f-]{36}\/plan$/, route => json(route, {}));
  await page.route(/\/api\/sessions\/[0-9a-f-]{36}\/task$/, route => json(route, { error: 'no task' }, 404));
  await page.route(/\/api\/sessions\/[0-9a-f-]{36}\/output$/, route => route.fulfill({ status: 200, contentType: 'application/octet-stream', body: 'ready\r\n' }));
  await page.route(/\/api\/hooks\/pending\//, route => json(route, {}));
  await page.route(/\/api\/sessions\/[0-9a-f-]{36}\/name$/, route => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON();
      state.posts.push(body);
      if (body.release) Object.assign(state, { name: state.automatic_name, source: 'clock', locked: false });
      else Object.assign(state, { name: body.name, source: 'user', locked: true });
    }
    const { posts, ...view } = state;
    json(route, { session_id: ID, ...view });
  });
  await page.routeWebSocket(/\/ws\/session\//, ws => ws.onMessage(() => {}));
  await page.addInitScript(id => {
    if (!localStorage.getItem('openpoet-tabs-state')) {
      localStorage.setItem('openpoet-tabs-state', JSON.stringify({ tabs: [{ sessionId: id, projectName: 'Site', sessionName: 'x' }], activeSessionId: id, timestamp: Date.now() }));
    }
  }, ID);
  await page.goto(baseURL, { waitUntil: 'domcontentloaded' });
  await page.waitForFunction(id => window.app?._initialURLRestored && window.app.openTabs.has(id), ID, { timeout: 20000 });
  return { context, page, state, errors };
}

const tabName = page => page.textContent(`.terminal-tab[data-session-id="${ID}"] .terminal-tab-name-text`);
const closed = page => page.waitForFunction(() => document.getElementById('modal-overlay').classList.contains('hidden'));

// The dialog opens once the current name arrives; a closed one stays in the DOM.
const dialogWith = (page, name) => page.waitForFunction(want =>
  !document.getElementById('modal-overlay').classList.contains('hidden')
  && document.getElementById('rename-session-input')?.value === want, name);

async function desktop(browser) {
  const { context, page, state, errors } = await open(browser, { width: 1366, height: 900 }, false);

  // From the tab: the name is text, never markup, and Enter saves it.
  await page.click(`.terminal-tab[data-session-id="${ID}"] .session-rename-btn`);
  await dialogWith(page, 'Site · 24/12 15:15');
  assert.equal(await page.locator('#rename-session-release').count(), 0, 'nothing to return to yet');
  await page.fill('#rename-session-input', '  Login <b>v2</b> "x" ');
  await page.keyboard.press('Enter');
  await closed(page);
  assert.deepEqual(state.posts, [{ name: 'Login <b>v2</b> "x"' }]);
  assert.equal(await tabName(page), 'Login <b>v2</b> "x"');

  // A blank name is not sent.
  await page.click(`.terminal-tab[data-session-id="${ID}"] .session-rename-btn`);
  await dialogWith(page, 'Login <b>v2</b> "x"');
  assert.match(await page.textContent('#rename-session-note'), /Agents cannot change it/);
  await page.fill('#rename-session-input', '   ');
  await page.keyboard.press('Enter');
  assert.equal(state.posts.length, 1);

  // Back to the automatic name.
  await page.click('#rename-session-release');
  await closed(page);
  assert.deepEqual(state.posts[1], { release: true });
  assert.equal(await tabName(page), 'Site · 24/12 15:15');

  // A name that changed on the server shows without a reload.
  await page.evaluate(id => window.app.handleStateUpdate({ entity: 'session', data: { action: 'renamed', session_id: id, name: 'Repair login' } }), ID);
  assert.equal(await tabName(page), 'Repair login');

  // From the card: the button renames and does not open the terminal.
  const card = await page.evaluate(id => {
    const holder = document.createElement('div');
    holder.innerHTML = window.app._renderSessionCard(window.app.sessions.find(s => s.id === id));
    holder.id = 'card-under-test';
    holder.style.cssText = 'position:fixed;top:0;left:0;width:360px;z-index:50';
    document.body.appendChild(holder);
    window.opened = 0;
    window.app.openTerminal = () => { window.opened++; };
    return holder.querySelector('.session-rename-btn').title;
  }, ID);
  assert.equal(card, 'Rename session');
  await page.click('#card-under-test .session-rename-btn');
  await dialogWith(page, 'Site · 24/12 15:15');
  assert.equal(await page.evaluate(() => window.opened), 0);
  assert.deepEqual(errors, []);
  await context.close();
}

async function mobile(browser) {
  const { context, page, state, errors } = await open(browser, { width: 390, height: 844 }, true);
  await page.evaluate(id => {
    const item = window.app.createMobileSessionItem(id, window.app.openTabs.get(id));
    item.id = 'item-under-test';
    item.style.cssText = 'position:fixed;top:0;left:0;right:0;z-index:50;display:flex';
    document.body.appendChild(item);
  }, ID);
  const button = page.locator('#item-under-test .session-rename-btn');
  assert.equal(await button.getAttribute('title'), 'Rename session');
  const box = await button.boundingBox();
  assert.ok(box.width >= 32 && box.height >= 32, `touch target ${box.width}x${box.height}`);
  await button.tap();
  await dialogWith(page, 'Site · 24/12 15:15');
  await page.fill('#rename-session-input', 'No celular');
  await page.tap('button[form="rename-session-form"]');
  await closed(page);
  assert.deepEqual(state.posts, [{ name: 'No celular' }]);
  assert.equal(await page.textContent('#item-under-test .mobile-session-item-name'), 'No celular');
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - innerWidth);
  assert.ok(overflow <= 0, `page overflows by ${overflow}px`);
  assert.deepEqual(errors, []);
  await context.close();
}

(async () => {
  const browser = await chromium.launch({ headless: true });
  try {
    await desktop(browser);
    await mobile(browser);
    console.log('session rename smoke: ok');
  } finally {
    await browser.close();
  }
})().catch(err => { console.error(err); process.exit(1); });
