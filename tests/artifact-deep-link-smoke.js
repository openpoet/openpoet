#!/usr/bin/env node

// A link to an artifact, opened cold on a phone-sized browser against a
// running dev instance: every link shape OpenPoet hands out has to land in the
// right viewer, on the right version, without the user finding their way there.
//
// The second half does it on a bad connection, on a phone and on a desktop, for
// a link to an artifact, a document and a task: a script that is slow, a script
// that fails and an item that cannot be fetched may delay the link, never lose it.

const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { chromium } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';

const page1 = '<!doctype html><html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1"><title>Link</title></head><body><h1 id="h">Deep link v1</h1></body></html>';
const page2 = page1.replace('Deep link v1', 'Deep link v2');

async function api(page, method, path, body) {
  return page.evaluate(async ({ method, path, body }) => {
    const response = await fetch(path, {
      method,
      headers: body ? { 'Content-Type': 'application/json' } : undefined,
      body: body ? JSON.stringify(body) : undefined,
    });
    const text = await response.text();
    let json = null;
    try { json = JSON.parse(text); } catch {}
    return { status: response.status, json, text };
  }, { method, path, body });
}

// Opens url in a browser context that has never seen the app (no cookies, no
// stored tabs), as a link tapped in a chat app would.
async function openCold(browser, url) {
  const context = await browser.newContext({
    viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2,
  });
  const page = await context.newPage();
  const errors = [];
  page.on('pageerror', err => errors.push(err.message));
  await page.goto(baseURL + url, { waitUntil: 'load' });
  return { context, page, errors };
}

async function viewerState(page) {
  return page.evaluate(() => {
    const overlay = document.getElementById('artifact-viewer-overlay');
    const frame = document.getElementById('artifact-viewer-frame');
    const rect = overlay ? overlay.getBoundingClientRect() : null;
    return {
      open: !!window.artifactViewer && window.artifactViewer.isOpen(),
      title: document.getElementById('artifact-viewer-name')?.textContent || '',
      version: document.getElementById('artifact-viewer-version')?.value || '',
      frameSrc: frame?.getAttribute('src') || '',
      status: document.getElementById('artifact-viewer-status')?.textContent || '',
      url: location.pathname + location.search + location.hash,
      fitsViewport: !!rect && rect.width <= window.innerWidth + 1 && document.documentElement.scrollWidth <= window.innerWidth + 1,
    };
  });
}

async function waitForViewer(page) {
  await page.waitForFunction(() => window.artifactViewer && window.artifactViewer.isOpen() &&
    document.getElementById('artifact-viewer-name')?.textContent !== 'Artifact', null, { timeout: 15000 });
  // The address is canonicalized once the restore finishes.
  await page.waitForFunction(() => !location.pathname.startsWith('/app') && location.search.includes('doc='), null, { timeout: 15000 });
}

const SCREENS = {
  phone: { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2 },
  desktop: { viewport: { width: 1280, height: 800 } },
};

// Opens url cold with rules for the network: [{ match, delay, abort, status }].
// The rules can be changed while the page runs. The service worker is off, as
// what it fetches would not go through them.
async function openWithRules(browser, screen, url, rules) {
  const context = await browser.newContext({ ...SCREENS[screen], serviceWorkers: 'block' });
  const page = await context.newPage();
  const net = { rules };
  await page.route('**/*', async route => {
    const { pathname } = new URL(route.request().url());
    const rule = net.rules.find(r => r.match.test(pathname));
    try {
      if (rule?.delay) await new Promise(resolve => setTimeout(resolve, rule.delay));
      if (rule?.until) await rule.until;
      if (rule?.abort) return await route.abort('connectionreset');
      if (rule?.status) return await route.fulfill({ status: rule.status, contentType: 'application/json', body: '{"error":"no"}' });
      if (rule?.edit) {
        const response = await route.fetch();
        return await route.fulfill({ response, body: rule.edit(await response.text()) });
      }
      return await route.continue();
    } catch { /* the page navigated away or closed */ }
  });
  await page.goto(baseURL + url, { waitUntil: 'commit' });
  return { context, page, net };
}

function linkState(page) {
  return page.evaluate(() => {
    const status = document.getElementById('link-status');
    const shown = id => !document.getElementById(id).classList.contains('hidden');
    const box = status.getBoundingClientRect();
    return {
      status: shown('link-status') ? status.dataset.state : '',
      text: document.getElementById('link-status-text').textContent,
      retry: shown('link-status-retry'),
      close: shown('link-status-close'),
      fits: box.left >= 0 && box.right <= window.innerWidth && document.documentElement.scrollWidth <= window.innerWidth + 1,
      artifactOpen: !!window.artifactViewer?.isOpen(),
      docOpen: !!window.docViewer && !window.docViewer.overlay.classList.contains('hidden'),
      doc: new URLSearchParams(location.search).get('doc') || '',
      version: new URLSearchParams(location.search).get('v') || '',
      pathname: location.pathname,
    };
  });
}

// Generous: the waits below end as soon as the state is reached, and a busy
// machine takes long to load several pages at once.
const PATIENCE = 45000;

const waitForStatus = (page, state) => page.waitForFunction(
  want => document.getElementById('link-status')?.dataset.state === want &&
    !document.getElementById('link-status').classList.contains('hidden'), state, { timeout: PATIENCE });

async function badConnection(browser, screen, link) {
  const label = what => `${screen}, ${link.name}: ${what}`;
  // The item is open, the notice is gone and the address names the item.
  const assertOpened = async (page, what) => {
    await page.waitForFunction(kind => {
      const viewer = kind === 'task' ? window.docViewer : window.artifactViewer;
      const name = document.getElementById(kind === 'task' ? 'doc-review-name' : 'artifact-viewer-name')?.textContent;
      return viewer && !viewer.overlay.classList.contains('hidden') && name && name !== 'Artifact' &&
        document.getElementById('link-status').classList.contains('hidden');
    }, link.kind, { timeout: PATIENCE }).catch(async err => {
      throw new Error(`${label(what)} did not open: ${JSON.stringify(await linkState(page).catch(() => null))} ${err.message}`);
    });
    const title = await page.locator(link.kind === 'task' ? '#doc-review-name' : '#artifact-viewer-name').textContent();
    assert.equal(title, link.title, label(what));
    await page.waitForFunction(token => new URLSearchParams(location.search).get('doc') === token, link.opened, { timeout: PATIENCE });
  };
  const assertFailed = async (page, what, text = /Não foi possível abrir o link/) => {
    await waitForStatus(page, 'failed').catch(async err => {
      throw new Error(`${label(what)} did not say it failed: ${JSON.stringify(await linkState(page).catch(() => null))} ${err.message}`);
    });
    // The address is settled right after the notice.
    await page.waitForFunction(() => app._initialURLRestored && !app._restoringURLState, null, { timeout: PATIENCE });
    const state = await linkState(page);
    assert.match(state.text, text, label(what));
    assert.equal(state.retry && state.close, true, label(`${what}: offers to try again`));
    assert.equal(state.fits, true, label(`${what}: the notice fits the screen`));
    assert.equal(state.artifactOpen || state.docOpen, false, label(`${what}: no empty viewer`));
    assert.equal(state.doc, link.token, label(`${what}: the address keeps the link`));
    assert.equal(state.version, link.version || '', label(`${what}: the address keeps the version`));
  };

  const slowScript = async () => {
    // Longer than the 1.5 s the app used to wait.
    const { context, page } = await openWithRules(browser, screen, link.url, [{ match: /mermaid/, delay: 4000 }]);
    await page.waitForFunction(() => typeof app !== 'undefined' && app._pendingLink, null, { timeout: PATIENCE });
    const state = await linkState(page);
    assert.equal(state.status, 'opening', label('slow script'));
    assert.match(state.text, /^Abrindo/, label('slow script'));
    assert.equal(state.doc, link.token, label('slow script: the address keeps the link'));
    await assertOpened(page, 'slow script');
    await context.close();
  };

  const failingLibrary = async () => {
    const { context, page } = await openWithRules(browser, screen, link.url, [{ match: /mermaid/, abort: true }]);
    await assertOpened(page, 'a library that fails');
    await context.close();
  };

  const failingViewer = async () => {
    const { context, page, net } = await openWithRules(browser, screen, link.url, [{ match: link.script, abort: true }]);
    await assertFailed(page, 'failing script', /parte da página não carregou/);
    net.rules = [];
    await page.click('#link-status-retry');
    await assertOpened(page, 'retry after a failing script');
    await context.close();
  };

  const failingFetch = async () => {
    const { context, page, net } = await openWithRules(browser, screen, link.url, [{ match: link.api, abort: true }]);
    await assertFailed(page, 'failing fetch');
    net.rules = [{ match: link.api, status: 500 }];
    await page.click('#link-status-retry');
    await page.waitForFunction(() => app._restoringURLState, null, { timeout: 2000 }).catch(() => {});
    await assertFailed(page, 'second failing fetch');
    net.rules = [];
    await page.click('#link-status-retry');
    await assertOpened(page, 'retry after a failing fetch');
    await context.close();
  };

  const reloadAndClose = async () => {
    const { context, page, net } = await openWithRules(browser, screen, link.url, [{ match: link.api, abort: true }]);
    await assertFailed(page, 'failing fetch before a reload');
    net.rules = [];
    await page.reload({ waitUntil: 'commit' });
    await assertOpened(page, 'reload after a failing fetch');
    net.rules = [{ match: link.api, abort: true }];
    await page.goto(baseURL + link.url, { waitUntil: 'commit' });
    await assertFailed(page, 'failing fetch before closing');
    await page.click('#link-status-close');
    const state = await linkState(page);
    assert.equal(state.status, '', label('closing the notice'));
    assert.equal(state.doc, '', label('closing the notice lets go of the link'));
    await context.close();
  };

  await Promise.all([slowScript(), failingLibrary(), failingViewer(), failingFetch(), reloadAndClose()]);
}

async function edgesOfABadConnection(browser, artifactId) {
  // Going somewhere else while the link waits: it does not open over it later.
  const leaves = async (go, view) => {
    let release;
    const until = new Promise(resolve => { release = resolve; });
    const { context, page } = await openWithRules(browser, 'desktop', `/app/artifact/${artifactId}`, [{ match: /mermaid/, until }]);
    await page.waitForFunction(() => typeof app !== 'undefined' && app._pendingLink, null, { timeout: PATIENCE });
    await go(page);
    assert.equal((await linkState(page)).status, '');
    release();
    await page.waitForFunction(() => !!window.artifactViewer, null, { timeout: PATIENCE });
    await page.waitForTimeout(500);
    const state = await linkState(page);
    assert.equal(state.artifactOpen, false, 'a link the user left does not open later');
    assert.equal(state.doc, '');
    assert.equal(await page.evaluate(() => new URLSearchParams(location.search).get('view')), view);
    await context.close();
  };
  // Taking long offers a retry without giving up.
  const takesLong = async () => {
    let release;
    const until = new Promise(resolve => { release = resolve; });
    const { context, page } = await openWithRules(browser, 'phone', `/app/artifact/${artifactId}`, [
      { match: /mermaid/, until },
      { match: /\/js\/app\.js$/, edit: source => source.replace('LINK_SLOW_MS = 15000', 'LINK_SLOW_MS = 300') },
    ]);
    // Until the styles load, the button the page hides counts as visible: the
    // notice comes first.
    await waitForStatus(page, 'opening');
    await page.locator('#link-status-retry').waitFor({ state: 'visible', timeout: PATIENCE });
    const state = await linkState(page);
    assert.equal(state.status, 'opening');
    assert.match(state.text, /lenta/);
    assert.equal(state.fits, true);
    release();
    await waitForViewer(page);
    assert.equal((await linkState(page)).status, '');
    await context.close();
  };
  // A version link that failed keeps its version.
  const version = async () => {
    const { context, page, net } = await openWithRules(browser, 'phone', `/app/artifact/${artifactId}?v=1`, [{ match: /^\/api\/artifacts\//, abort: true }]);
    await waitForStatus(page, 'failed');
    assert.equal((await linkState(page)).version, '1');
    net.rules = [];
    await page.click('#link-status-retry');
    await waitForViewer(page);
    assert.equal((await viewerState(page)).version, '1');
    await context.close();
  };
  await Promise.all([
    leaves(page => page.click('.nav-item[data-view="sessions"]'), 'sessions'),
    leaves(page => page.evaluate(() => app.showTerminalView()), 'terminal'), // a notification opens a session this way
    takesLong(),
    version(),
  ]);
}

async function main() {
  const browser = await chromium.launch({ headless: true });
  const setup = await browser.newPage();
  let artifactId = '';
  let documentId = ''; // the document the test creates, which is an artifact too
  let projectId = 0;   // the project that holds the task of the task links
  const projectDir = fs.mkdtempSync(path.join(os.tmpdir(), 'openpoet-deep-link-'));
  try {
    await setup.goto(baseURL, { waitUntil: 'networkidle' });
    const created = await api(setup, 'POST', '/api/artifacts', { title: 'E2E deep link', html: page1, session_id: `e2e-deep-link-${Date.now()}` });
    assert.equal(created.status, 201, created.text);
    artifactId = created.json.id;
    assert.equal(created.json.link, `/app/artifact/${artifactId}`);
    const updated = await api(setup, 'PUT', `/api/artifacts/${artifactId}`, { html: page2, base_version: 1 });
    assert.equal(updated.status, 200, updated.text);
    const document_ = await api(setup, 'POST', '/api/documents', { title: 'E2E deep link doc', content: '# Deep link doc\n\nBody.' });
    assert.equal(document_.status, 201, document_.text);
    const docId = document_.json.id;
    documentId = docId;

    // The link the server hands out is the path form.
    const link = await api(setup, 'GET', `/api/links?kind=artifact&id=${artifactId}`);
    assert.equal(link.status, 200, link.text);
    assert.equal(link.json.path, `/app/artifact/${artifactId}`);
    const canonical = `/?view=projects&doc=artifact%3A${artifactId}`;

    // --- the path link opens the artifact viewer on the current version
    let opened = await openCold(browser, link.json.path);
    await waitForViewer(opened.page);
    let state = await viewerState(opened.page);
    assert.equal(state.title, 'E2E deep link');
    assert.equal(state.version, '2');
    assert.match(state.frameSrc, new RegExp(`/api/artifacts/${artifactId}/render\\?v=2$`));
    assert.equal(state.url, canonical, 'the address is rewritten into the canonical form');
    assert.equal(state.fitsViewport, true, 'the viewer fits a phone screen');
    const heading = await opened.page.frameLocator('#artifact-viewer-frame').locator('#h').textContent();
    assert.equal(heading, 'Deep link v2');
    assert.deepEqual(opened.errors, []);
    await opened.context.close();

    // --- a version link opens that version and keeps it in the address
    opened = await openCold(browser, `/app/artifact/${artifactId}?v=1`);
    await waitForViewer(opened.page);
    state = await viewerState(opened.page);
    assert.equal(state.version, '1');
    assert.match(state.frameSrc, /render\?v=1$/);
    assert.equal(state.url, `${canonical}&v=1`);
    // Reloading that address opens the same version again.
    await opened.page.reload({ waitUntil: 'load' });
    await waitForViewer(opened.page);
    assert.equal((await viewerState(opened.page)).version, '1');
    // Moving to the latest version drops it from the address.
    await opened.page.selectOption('#artifact-viewer-version', '2');
    await opened.page.waitForFunction(() => !location.search.includes('v='), null, { timeout: 5000 });
    assert.equal((await viewerState(opened.page)).url, canonical);
    await opened.context.close();

    // --- the query form and the notification form open it too
    for (const shape of [`/?doc=artifact:${artifactId}`, `/#link=${encodeURIComponent(`/app/artifact/${artifactId}`)}`]) {
      opened = await openCold(browser, shape);
      await waitForViewer(opened.page);
      state = await viewerState(opened.page);
      assert.equal(state.title, 'E2E deep link', `opened ${shape}`);
      assert.equal(state.url, canonical, `opened ${shape}`);
      await opened.context.close();
    }

    // --- a document is an artifact: its document link leads to the artifact viewer
    opened = await openCold(browser, `/app/doc/${docId}`);
    await opened.page.waitForFunction(() => window.artifactViewer?.isOpen(), null, { timeout: 15000 });
    await opened.page.waitForFunction(() => !location.pathname.startsWith('/app'), null, { timeout: 15000 });
    assert.equal(await opened.page.evaluate(() => window.docViewer.overlay.classList.contains('hidden')), true,
      'a document must not open in the markdown document overlay');
    assert.equal(await opened.page.evaluate(() => location.pathname + location.search), `/?view=projects&doc=artifact%3A${docId}`);
    await opened.page.frameLocator('#artifact-viewer-frame').locator('#openpoet-markdown h1:text-is("Deep link doc")').waitFor({ timeout: 15000 });
    await opened.context.close();

    // --- a document link that names no artifact is still the app's to open: it
    // lands on the canonical address and shows nothing that does not exist
    opened = await openCold(browser, '/app/doc/zzzz0000');
    await waitForStatus(opened.page, 'failed');
    assert.match((await linkState(opened.page)).text, /não existe/);
    assert.equal((await linkState(opened.page)).pathname, '/');
    assert.equal(await opened.page.evaluate(() => window.artifactViewer.isOpen()), false);
    await opened.context.close();

    // --- a link to an artifact that does not exist says so
    opened = await openCold(browser, '/app/artifact/zzzz0000');
    await waitForStatus(opened.page, 'failed');
    assert.match((await linkState(opened.page)).text, /não existe/);
    assert.equal(await opened.page.evaluate(() => window.artifactViewer.isOpen()), false);
    await opened.context.close();

    // --- an /app path that is not a link goes home
    opened = await openCold(browser, '/app/nothing/here');
    await opened.page.waitForFunction(() => location.pathname === '/', null, { timeout: 15000 });
    assert.equal(await opened.page.evaluate(() => window.artifactViewer.isOpen()), false);
    await opened.context.close();

    // --- the same links on a bad connection
    const project = await api(setup, 'POST', '/api/projects', { name: `E2E deep link ${Date.now()}`, path: projectDir, type: 'local' });
    assert.equal(project.status, 201, project.text);
    projectId = project.json.id;
    const task = await api(setup, 'POST', `/api/projects/${projectId}/tasks`, { title: 'E2E deep link task' });
    assert.equal(task.status, 201, task.text);
    const taskToken = `task:${projectId}:${task.json.id}`;
    const links = [
      { name: 'artifact', kind: 'artifact', url: `/app/artifact/${artifactId}`, token: `artifact:${artifactId}`, opened: `artifact:${artifactId}`,
        title: 'E2E deep link', script: /artifact-viewer\.js$/, api: new RegExp(`^/api/artifacts/${artifactId}$`) },
      // The server turns /app/doc/<id> into the artifact's link; the query form
      // goes through the document viewer.
      { name: 'document', kind: 'document', url: `/?doc=${docId}`, token: docId, opened: `artifact:${docId}`,
        title: 'E2E deep link doc', script: /doc-viewer\.js$/, api: new RegExp(`^/api/documents/${docId}$`) },
      { name: 'document path', kind: 'document', url: `/app/doc/${docId}`, token: `artifact:${docId}`, opened: `artifact:${docId}`,
        title: 'E2E deep link doc', script: /artifact-viewer\.js$/, api: new RegExp(`^/api/artifacts/${docId}$`) },
      { name: 'task', kind: 'task', url: `/app/task/${projectId}/${task.json.id}`, token: taskToken, opened: taskToken,
        title: 'E2E deep link task', script: /doc-viewer\.js$/, api: new RegExp(`^/api/projects/${projectId}/tasks/${task.json.id}$`) },
    ];
    for (const screen of Object.keys(SCREENS)) {
      for (const badLink of links) await badConnection(browser, screen, badLink);
    }
    await edgesOfABadConnection(browser, artifactId);

    console.log('artifact deep link smoke: OK');
  } finally {
    for (const id of [artifactId, documentId]) {
      if (id) await api(setup, 'PATCH', `/api/artifacts/${id}`, { status: 'archived' }).catch(() => {});
    }
    if (projectId) await api(setup, 'DELETE', `/api/projects/${projectId}`).catch(() => {});
    fs.rmSync(projectDir, { recursive: true, force: true });
    await browser.close();
  }
}

main().catch(err => {
  console.error(err);
  process.exit(1);
});
