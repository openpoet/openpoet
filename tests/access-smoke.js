// Requires the disposable HTTP fixture in TestAccessLabBrowser.
const { chromium } = require('playwright');
const assert = require('node:assert/strict');

async function run() {
  const origin = new URL(process.argv[2]);
  assert.equal(origin.hostname, '127.0.0.1');
  assert.equal(origin.protocol, 'http:');
  assert.ok(Number(origin.port) > 10000);
  const browser = await chromium.launch();
  try {
    for (const mobile of [false, true]) {
      const page = await browser.newPage({
        viewport: {width: mobile ? 375 : 1280, height: 812},
        hasTouch: mobile, colorScheme: mobile ? 'dark' : 'light'
      });
      page.setDefaultTimeout(7000);
      const errors = [];
      page.on('pageerror', () => errors.push('page'));
      page.on('console', entry => { if (entry.type() === 'error') errors.push('console'); });
      page.on('response', response => { if (!response.ok()) errors.push(response.status()); });
      await page.goto(origin.href);
      await page.goto(origin.origin + '/api/access/');
      const check = page.getByRole('button', {name: 'Check Codex version'});
      await check.click();
      const allow = page.getByRole('button', {name: 'Allow until revoked'});
      if (mobile) await allow.tap();
      else await allow.press('Enter');
      await page.getByText('codex.version · approved').waitFor();
      await check.click();
      await page.locator('#status').getByText('0.0.1').waitFor();
      await page.getByRole('button', {name:'Revoke',exact:true}).click();
      await page.getByText('codex.version · revoked').first().waitFor();
      await page.locator('#grants').getByText('codex.version · approved').waitFor({state:'detached'});
      assert.equal(await page.evaluate(() => document.body.scrollWidth <= innerWidth), true);
      assert.deepEqual(errors, []);
      await page.close();
    }
  } finally {
    await browser.close();
  }
}
run().catch(() => { console.error('Access HTTP fixture failed'); process.exitCode = 1; });
