#!/usr/bin/env node

// Browser profiles in the project's MCP block: list, create (dedicated and
// extension), the token never coming back, the default profile, sharing
// with another project on the same host, toggle and delete. Runs against a
// dev instance (OPENPOET_E2E_URL) on a throwaway project it removes.

const assert = require('node:assert/strict');
const { chromium } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';

async function main() {
  const browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ viewport: { width: 390, height: 844 } });
  const consoleErrors = [];
  page.on('pageerror', err => consoleErrors.push(err.message));
  let projectId = null;
  let peerId = null;

  try {
    await page.goto(baseURL, { waitUntil: 'networkidle' });
    projectId = await page.evaluate(async () => {
      const p = await window.app.api('POST', '/projects', { name: `bp-e2e-${Date.now()}`, path: '/tmp', type: 'local' });
      const holder = document.createElement('div');
      holder.id = 'project-mcps-list';
      document.body.appendChild(holder);
      await window.app.loadProjectMCPServers(p.id);
      return p.id;
    });
    await page.waitForSelector('#project-browser-profiles .meta-empty');

    // Dedicated profile through the modal.
    await page.evaluate(id => window.app.showBrowserProfileModal(id), projectId);
    await page.fill('#browser-profile-form [name="name"]', 'work');
    assert.equal(await page.isVisible('#browser-profile-form [name="user_data_dir"]'), true);
    assert.equal(await page.isVisible('#browser-profile-form [name="extension_token"]'), false);
    await page.fill('#browser-profile-form [name="user_data_dir"]', '/home/dev/.cache/openpoet-browser/work');
    await page.evaluate(id => window.app.saveBrowserProfile(id, null), projectId);
    await page.waitForSelector('#project-browser-profiles .tp-tool-name:has-text("playwright-work")');

    // Extension profile with a token: the token is write-only.
    await page.evaluate(id => window.app.showBrowserProfileModal(id), projectId);
    await page.fill('#browser-profile-form [name="name"]', 'home');
    await page.selectOption('#browser-profile-form [name="mode"]', 'extension');
    assert.equal(await page.isVisible('#browser-profile-form [name="user_data_dir"]'), false);
    await page.fill('#browser-profile-form [name="extension_token"]', 'smoke-token-value');
    await page.fill('#browser-profile-form [name="profile_dir_name"]', 'Profile 1');
    await page.evaluate(id => window.app.saveBrowserProfile(id, null), projectId);
    await page.waitForSelector('#project-browser-profiles .tp-tool-name:has-text("playwright-home")');

    const listed = await page.evaluate(id => window.app.api('GET', `/projects/${id}/browser-profiles`), projectId);
    const raw = JSON.stringify(listed);
    assert.ok(!raw.includes('smoke-token-value'), 'token returned by the API');
    const home = listed.browser_profiles.find(p => p.name === 'home');
    assert.equal(home.has_extension_token, true);
    assert.equal(home.mcp_server, 'playwright-home');
    assert.equal(home.profile_dir_name, 'Profile 1');
    const text = await page.textContent('#project-browser-profiles');
    assert.ok(text.includes('token set'), 'list does not say the token is set');

    // Invalid input is refused with a toast, nothing created.
    await page.evaluate(id => window.app.showBrowserProfileModal(id), projectId);
    await page.fill('#browser-profile-form [name="name"]', 'bad');
    await page.fill('#browser-profile-form [name="user_data_dir"]', 'relative/dir');
    await page.evaluate(id => window.app.saveBrowserProfile(id, null), projectId);
    const afterBad = await page.evaluate(id => window.app.api('GET', `/projects/${id}/browser-profiles`), projectId);
    assert.equal(afterBad.browser_profiles.length, 2, 'relative directory was accepted');
    await page.evaluate(() => window.app.hideModal());

    // Default profile through the selector.
    await page.selectOption(`#bp-default-${projectId}`, 'home');
    await page.waitForFunction(() => (window.app._browserProfiles || []).some(p => p.name === 'home' && p.is_default));
    const withDefault = await page.evaluate(id => window.app.api('GET', `/projects/${id}/browser-profiles`), projectId);
    assert.equal(withDefault.default_profile, 'home');

    // Shared on the host: another local project gets it, read-only.
    await page.evaluate(([id, pid]) => window.app.showBrowserProfileModal(id, pid), [projectId, home.id]);
    await page.check('#browser-profile-form [name="shared"]');
    await page.evaluate(([id, pid]) => window.app.saveBrowserProfile(id, pid), [projectId, home.id]);
    peerId = await page.evaluate(async () => (await window.app.api('POST', '/projects', { name: `bp-e2e-peer-${Date.now()}`, path: '/tmp', type: 'local' })).id);
    const peer = await page.evaluate(id => window.app.api('GET', `/projects/${id}/browser-profiles`), peerId);
    const inherited = peer.browser_profiles.find(p => p.name === 'home');
    assert.ok(inherited && inherited.inherited && inherited.shared, 'shared profile did not reach the other project');
    assert.ok(!JSON.stringify(peer).includes('smoke-token-value'), 'token returned to the other project');
    await page.evaluate(id => window.app.loadBrowserProfiles(id), peerId);
    assert.ok((await page.textContent('#project-browser-profiles')).includes('shared from another project'));
    await page.evaluate(id => window.app.loadBrowserProfiles(id), projectId);

    // Toggle and delete.
    const work = listed.browser_profiles.find(p => p.name === 'work');
    await page.evaluate(([id, pid]) => window.app.toggleBrowserProfile(id, pid, false), [projectId, work.id]);
    const toggled = await page.evaluate(id => window.app.api('GET', `/projects/${id}/browser-profiles`), projectId);
    assert.equal(toggled.browser_profiles.find(p => p.name === 'work').enabled, false);
    page.on('dialog', d => d.accept());
    await page.evaluate(([id, pid]) => window.app.deleteBrowserProfile(id, pid), [projectId, work.id]);
    const remaining = await page.evaluate(id => window.app.api('GET', `/projects/${id}/browser-profiles`), projectId);
    assert.deepEqual(remaining.browser_profiles.map(p => p.name), ['home']);

    assert.deepEqual(consoleErrors, [], `page errors: ${consoleErrors.join(' | ')}`);
    console.log('browser-profiles smoke: OK');
  } finally {
    for (const id of [peerId, projectId]) {
      if (id) {
        await page.evaluate(pid => window.app.api('DELETE', `/projects/${pid}`).catch(() => {}), id).catch(() => {});
      }
    }
    await browser.close();
  }
}

main().catch(err => {
  console.error(err);
  process.exit(1);
});
