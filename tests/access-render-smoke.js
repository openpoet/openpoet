const { chromium } = require('playwright');
const assert = require('node:assert/strict');
const fs = require('node:fs');

async function run() {
  const browser = await chromium.launch();
  try {
    for (const mobile of [false, true]) {
      const page = await browser.newPage({
        viewport: { width: mobile ? 375 : 1280, height: 812 },
        hasTouch: mobile, colorScheme: mobile ? 'dark' : 'light'
      });
      const errors = [];
      page.on('pageerror', () => errors.push('page'));
      page.on('console', entry => { if (entry.type() === 'error') errors.push('console'); });
      let state = 'pending';
      await page.route('**/*', route => {
        const path = new URL(route.request().url()).pathname;
        if (path === '/api/access/') return route.fulfill({path: 'web/templates/access.html'});
        if (path === '/static/js/access.js' || path === '/static/css/access.css') {
          return route.fulfill({body: fs.readFileSync('web' + path), contentType: path.endsWith('.js') ? 'text/javascript' : 'text/css'});
        }
        if (path.endsWith('/decision')) state = 'approved';
        if (path.endsWith('/revoke')) state = 'stopping';
        if (path.endsWith('/discards/use-1/close') && route.request().method() === 'POST' &&
            route.request().postDataJSON().Reason === 'security_incident') state = 'closed_unconfirmed';
        const json = path.endsWith('/grants') ? [{
          OverdueUse: state === 'stopping' ? 'use-1' : '', ID: 'sample', Operation: 'codex.version', Consumer: 'worker', Client: 'app', State: state,
          Project: 1, Host: 'host', Target: 'dev', Account: 'user', Owner: 'owner',
          Purpose: 'compatibility', Credential: 'sample', Delivery: 'mediated', Active: 0
        }] : [];
        return route.fulfill({json});
      });
      await page.goto('http://127.0.0.1:8080/api/access/');
      const allow = page.getByRole('button', {name: 'Allow until revoked'});
      if (mobile) await allow.tap();
      else await allow.press('Enter');
      await page.getByRole('button', {name: 'Revoke'}).click();
      await page.getByText('codex.version · stopping').waitFor();
      const close = page.getByRole('button', {name: 'Close without confirmation'});
      assert.equal(await close.count(), 1);
      page.once('dialog', d => d.dismiss());
      await close.click();
      await page.getByText('codex.version · stopping').waitFor();
      page.once('dialog', d => d.accept());
      if (mobile) await close.tap();
      else await close.press('Enter');
      await page.getByText('codex.version · Closed without confirmation').waitFor({timeout: 5000});
      assert.equal(await close.count(), 0);
      assert.equal(await page.evaluate(() => document.body.scrollWidth <= innerWidth), true);
      assert.deepEqual(errors, []);
      await page.close();
    }
  } finally {
    await browser.close();
  }
}
run().catch(err => { console.error(err.message); process.exitCode = 1; });
