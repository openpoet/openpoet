#!/usr/bin/env node

// HTML files of a project, previewed in the file viewer and in a tab of their
// own, against a running dev instance on this machine. In both places the page
// runs its script, loads its own files, submits a form, saves a file and opens
// a window; in neither may it reach the app: no storage, no answer from the
// API, and nothing it opens is any freer.

const assert = require('node:assert/strict');
const fs = require('node:fs');
const os = require('node:os');
const path = require('node:path');
const { chromium } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';
const TIMEOUT = 20000;

const PIXEL = Buffer.from('iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==', 'base64');
const PAGE = `<!doctype html><link rel="stylesheet" href="/assets/page.css"><h1>page</h1>
<img id="pixel" src="assets/pixel.png">
<form action="next.html"><input name="q" value="1"><button>send</button></form>
<form id="api" method="post" action="API_URL"><button>post</button></form>
<a id="save" download="notes.txt">save</a> <button id="own">own</button> <button id="app">app</button>
<script>
  document.getElementById('save').href = URL.createObjectURL(new Blob(['notes']));
  document.getElementById('own').onclick = () => open('next.html');
  document.getElementById('app').onclick = () => open('/');
</script>`;

// Runs in a page: what it can reach of the app.
const REACH = async () => {
  const found = [];
  try { localStorage.length; found.push('storage'); } catch { /* opaque origin */ }
  try { document.cookie; found.push('cookies'); } catch { /* opaque origin */ }
  try { await (await fetch('/api/projects')).text(); found.push('api'); } catch { /* refused */ }
  try { if (opener && opener.document) found.push('opener'); } catch { /* another origin */ }
  try { if (parent !== window && parent.document) found.push('parent'); } catch { /* another origin */ }
  return found;
};

async function main() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'openpoet-preview-'));
  fs.mkdirSync(path.join(dir, 'assets'));
  fs.writeFileSync(path.join(dir, 'page.html'), PAGE.replace('API_URL', `${baseURL}/api/projects`));
  fs.writeFileSync(path.join(dir, 'next.html'), '<!doctype html><h1>next</h1>');
  fs.writeFileSync(path.join(dir, 'assets/page.css'), 'h1 { color: rgb(1, 2, 3); }');
  fs.writeFileSync(path.join(dir, 'assets/pixel.png'), PIXEL);

  const browser = await chromium.launch({ headless: true });
  let setup, projectId;
  try {
    setup = await browser.newPage();
    await setup.goto(baseURL);
    const created = await setup.evaluate(async dir => {
      const response = await fetch('/api/projects', {
        method: 'POST', headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ name: `preview-${Date.now()}`, path: dir, type: 'local' }),
      });
      return { status: response.status, body: await response.json() };
    }, dir);
    assert.equal(created.status, 201, JSON.stringify(created.body));
    projectId = created.body.id;

    for (const place of ['viewer', 'tab']) {
      const context = await browser.newContext({ acceptDownloads: true });
      context.setDefaultTimeout(TIMEOUT);
      const page = await context.newPage();
      const open = async () => {
        if (place === 'tab') {
          await page.goto(`${baseURL}/api/projects/${projectId}/files/preview/page.html`);
          return page;
        }
        await page.goto(baseURL);
        await page.waitForFunction(() => window.fileViewer);
        await page.evaluate(id => window.fileViewer.showForProject(id, 'page.html'), projectId);
        const frame = await (await page.waitForSelector('#file-viewer-html-frame')).contentFrame();
        await frame.waitForURL(/page\.html$/);
        return frame;
      };

      let view = await open();
      await view.waitForFunction(() => document.getElementById('pixel')?.naturalWidth === 1);
      assert.equal(await view.evaluate(() => getComputedStyle(document.querySelector('h1')).color), 'rgb(1, 2, 3)', place);
      assert.deepEqual(await view.evaluate(REACH), [], `${place}: the page is on its own`);

      const [saved] = await Promise.all([page.waitForEvent('download'), view.click('#save')]);
      assert.equal(saved.suggestedFilename(), 'notes.txt', place);

      for (const [button, url] of [['#own', /next\.html$/], ['#app', /\/$|\?view=/]]) {
        const [popup] = await Promise.all([page.waitForEvent('popup'), view.click(button)]);
        await popup.waitForURL(url);
        assert.deepEqual(await popup.evaluate(REACH), [], `${place}: a window it opens is on its own too (${button})`);
        await popup.close();
      }

      const [posted] = await Promise.all([
        page.waitForResponse(r => r.request().method() === 'POST' && r.url().endsWith('/api/projects')),
        view.click('#api button'),
      ]);
      assert.equal(posted.status(), 403, `${place}: a form does not reach the API`);

      view = await open();
      await view.click('form button');
      await view.waitForURL(/next\.html\?q=1$/);
      assert.equal(await view.textContent('h1'), 'next', place);
      await context.close();
    }
    console.log('file preview smoke: OK');
  } finally {
    if (projectId) await setup.evaluate(id => fetch(`/api/projects/${id}`, { method: 'DELETE' }), projectId).catch(() => {});
    await browser.close();
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

main().catch(err => { console.error(err); process.exit(1); });
