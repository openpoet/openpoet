#!/usr/bin/env node

// Settings > Automation Clients, for real: builds OpenPoet, starts it on a
// throwaway database and a free port, creates a test client with the CLI and,
// on a phone and on a desktop screen, grants a scope (the refused call then
// works), removes it (the call is refused again) and meets an edit made
// meanwhile. The server never restarts and the token never changes.
//
//   node tests/automation-clients-smoke.js [SCREENSHOT_DIR]

const assert = require('node:assert/strict');
const { execFileSync, spawn } = require('node:child_process');
const fs = require('node:fs');
const net = require('node:net');
const os = require('node:os');
const path = require('node:path');
const { chromium } = require('playwright');

const root = path.resolve(__dirname, '..');
const shots = process.argv[2];

const freePort = () => new Promise((resolve, reject) => {
  const server = net.createServer();
  server.on('error', reject);
  server.listen(0, '127.0.0.1', () => {
    const { port } = server.address();
    server.close(() => resolve(port));
  });
});

async function main() {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'openpoet-ac-'));
  const db = path.join(dir, 'test.db');
  let server;
  let browser;
  try {
    execFileSync('go', ['build', '-o', dir, './cmd/openpoet', './cmd/openpoet-automation-client'], { cwd: root, stdio: 'inherit' });
    const port = await freePort();
    const base = `http://127.0.0.1:${port}`;
    const home = path.join(dir, 'home');
    fs.mkdirSync(home);
    const env = { PATH: process.env.PATH, HOME: home, TMPDIR: dir, OPENPOET_DB: db };
    const log = fs.openSync(path.join(dir, 'server.log'), 'w');
    server = spawn(path.join(dir, 'openpoet'), ['-port', String(port), '-bind', '127.0.0.1', '-db', db], { cwd: dir, env, stdio: ['ignore', log, log] });
    const until = Date.now() + 60000;
    for (;;) {
      if (await fetch(`${base}/api/version`).then(r => r.ok, () => false)) break;
      assert.ok(server.exitCode === null && Date.now() < until, `the server did not start: ${fs.readFileSync(path.join(dir, 'server.log'), 'utf8').slice(-2000)}`);
      await new Promise(resolve => setTimeout(resolve, 200));
    }

    const created = JSON.parse(execFileSync(path.join(dir, 'openpoet-automation-client'),
      ['--db', db, '--name', 'test-client', '--scopes', 'tasks:read,projects:read'], { env, encoding: 'utf8', stdio: ['ignore', 'pipe', 'ignore'] }));
    // One command envelope per key: the refused one is sent again as it was.
    const listWorkspaces = async key => {
      const response = await fetch(`${base}/api/automation/v1/commands`, {
        method: 'POST',
        headers: { Authorization: `Bearer ${created.token}`, 'Content-Type': 'application/json' },
        body: JSON.stringify({ command_id: key, idempotency_key: key, capability: 'workspaces.list', target: {}, payload: {} }),
      });
      return { status: response.status, body: await response.text() };
    };
    const selfGrant = await fetch(`${base}/api/config/automation-clients/${created.client_id}/scopes`, {
      method: 'PUT',
      headers: { Authorization: `Bearer ${created.token}`, 'Content-Type': 'application/json' },
      body: JSON.stringify({ scopes: ['workspaces:read'], expected_scopes: ['projects:read', 'tasks:read'] }),
    });
    assert.equal(selfGrant.status, 403, 'a client changed its own scopes');

    browser = await chromium.launch({ headless: true });
    for (const width of [390, 1366]) {
      const mobile = width === 390;
      const context = await browser.newContext({ viewport: { width, height: mobile ? 844 : 768 }, hasTouch: mobile, isMobile: mobile });
      const page = await context.newPage();
      page.setDefaultTimeout(15000);
      const errors = [];
      const answers = [];
      page.on('pageerror', error => errors.push(error.message));
      page.on('response', response => {
        if (response.url().includes('/automation-clients')) answers.push(response.text().catch(() => ''));
      });
      const shot = name => shots && page.screenshot({ path: path.join(shots, `${name}-${width}.png`) });

      await page.goto(`${base}/?view=config&config_tab=settings`, { waitUntil: 'load' });
      const card = page.locator('.ac-client', { hasText: 'test-client' });
      await card.waitFor();
      await card.scrollIntoViewIfNeeded();
      await shot('list');
      const open = async () => {
        await card.getByRole('button', { name: 'Permissions' }).click();
        await page.locator('.ac-scope').first().waitFor();
      };
      const box = page.locator('.ac-scope input[value="workspaces:read"]');
      const review = page.locator('#automation-review-btn');
      const confirm = page.locator('.confirm-modal');
      // Confirms the review and waits for the answer and for the screen it draws.
      const save = async want => {
        const answered = page.waitForResponse(r => r.url().endsWith('/scopes') && r.request().method() === 'PUT');
        await confirm.getByRole('button', { name: 'Save' }).click();
        assert.equal((await answered).status(), want);
        if (want === 200) await page.locator('#automation-review-btn:disabled').waitFor();
        else await page.locator('.ac-notice', { hasText: 'changed while you were editing' }).waitFor();
      };
      // Another person saves these scopes on top of the current ones.
      const saveElsewhere = scope => page.evaluate(async ([id, added]) => {
        const { client } = await window.app.api('GET', `/config/automation-clients/${id}`);
        await window.app.api('PUT', `/config/automation-clients/${id}/scopes`, { scopes: [...client.scopes, added], expected_scopes: client.scopes });
      }, [created.client_id, scope]);

      // Grant.
      assert.equal((await listWorkspaces(`a-${width}`)).status, 403);
      await open();
      assert.equal(await review.isDisabled(), true);
      await box.check();
      await box.scrollIntoViewIfNeeded();
      await shot('edit');
      await review.click();
      const grantText = await confirm.innerText();
      assert.ok(/Grant/.test(grantText) && /workspaces:read/.test(grantText) && !/Remove/.test(grantText), grantText);
      await shot('confirm-grant');
      assert.equal((await listWorkspaces(`b-${width}`)).status, 403, 'granted before the confirmation');
      await save(200);
      const granted = await listWorkspaces(`a-${width}`);
      assert.equal(granted.status, 200, granted.body);

      // Remove.
      await box.uncheck();
      await review.click();
      assert.ok(/Remove/.test(await confirm.innerText()));
      await save(200);
      const refused = await listWorkspaces(`c-${width}`);
      assert.equal(refused.status, 403, refused.body);
      await page.locator('.ac-history').scrollIntoViewIfNeeded();
      await shot('history');

      // Somebody else saves while this person is editing.
      await box.check();
      await saveElsewhere('git:read');
      await review.click();
      await save(409);
      assert.equal((await listWorkspaces(`d-${width}`)).status, 403, 'the conflicting edit was saved');
      assert.equal(await page.locator('.ac-scope input[value="git:read"]').isChecked(), true, 'the other change is not shown');
      assert.equal(await box.isChecked(), true, 'this person\'s change was lost');
      await page.locator('.ac-notice').scrollIntoViewIfNeeded();
      await shot('conflict');
      await review.click();
      assert.ok(!/git:read/.test(await confirm.innerText()), 'the other change is presented as this person\'s');
      await save(200);

      // Somebody else already made the same change: nothing is left to review.
      const skills = page.locator('.ac-scope input[value="skills:read"]');
      await skills.check();
      await saveElsewhere('skills:read');
      await review.click();
      await save(409);
      assert.match(await page.locator('.ac-notice').innerText(), /nothing left to save/);
      assert.equal(await review.isDisabled(), true);
      assert.equal(await skills.isChecked(), true);

      // Back to the start, for the next screen size.
      await box.uncheck();
      await skills.uncheck();
      await page.locator('.ac-scope input[value="git:read"]').uncheck();
      await review.click();
      await save(200);

      const overflow = await page.evaluate(() => {
        const modal = document.getElementById('modal-container');
        return Math.max(document.documentElement.scrollWidth - innerWidth, modal.scrollWidth - modal.clientWidth);
      });
      assert.ok(overflow <= 0, `horizontal overflow of ${overflow}px at ${width}`);
      const secret = created.token.split('_').slice(1).join('_');
      const [prefix, rest] = secret.split('.');
      const seen = (await Promise.all(answers)).join('\n') + await page.content();
      assert.ok(!seen.includes(prefix) && !seen.includes(rest), 'part of the token reached the browser');
      assert.deepEqual(errors, []);
      await context.close();
    }
    const serverLog = fs.readFileSync(path.join(dir, 'server.log'), 'utf8');
    assert.ok(!serverLog.includes(created.token.split('.')[1]), 'the token is in the log');
    assert.equal(server.exitCode, null, 'the server restarted');
    console.log('automation-clients smoke: OK');
  } finally {
    await browser?.close();
    if (server && server.exitCode === null) {
      const exited = new Promise(resolve => server.once('exit', resolve));
      server.kill('SIGTERM');
      const force = setTimeout(() => server.kill('SIGKILL'), 10000);
      await exited;
      clearTimeout(force);
    }
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

main().catch(error => {
  console.error(error);
  process.exit(1);
});
