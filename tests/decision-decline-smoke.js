#!/usr/bin/env node

// "Excluir card" and free text in the decision view, against a running
// instance: a yes/no card offers "Write my own answer" and its text arrives
// as text (no option); a strict choice (allow_custom_answer false) does not
// offer it; "Excluir card" sits in the "more" menu, asks first ("Cancelar"
// keeps the card), then takes the card out of the queue as declined, with the
// decision.declined event and no answer. Desktop and an emulated Android
// phone (real taps).
//
//   OPENPOET_E2E_URL  instance (default http://localhost:8080)
//   OPENPOET_E2E_DB   its SQLite database, read only (default ./openpoet.db)
//   OPENPOET_E2E_ONLY desktop|android to run one profile

const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const path = require('node:path');
const { chromium, devices } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';
const dbPath = process.env.OPENPOET_E2E_DB || path.join(__dirname, '..', 'openpoet.db');
const RUN = `e2e-decline-${Date.now()}`;
const CONTEXT = 'Context long enough for a decision card, written by the smoke test.';

if (/:8081(\/|$)/.test(baseURL)) {
  console.error('port 8081 is production: refusing to run');
  process.exit(1);
}

function sql(query) {
  const out = execFileSync('sqlite3', ['-readonly', '-json', dbPath, query], { encoding: 'utf8' });
  return out.trim() ? JSON.parse(out) : [];
}
const quote = (value) => `'${String(value).replace(/'/g, "''")}'`;
const answersOf = (id) => sql(`select option_id, option_label, text from decision_card_answers where card_id = ${quote(id)} order by id`);
const rowOf = (id) => sql(`select status, declined, cancel_reason from decision_cards where id = ${quote(id)}`)[0];
const eventsOf = (id) => sql(`select event_type, payload_json from event_outbox where aggregate_id = ${quote(id)} order by sequence`)
  .map(row => ({ type: row.event_type, payload: JSON.parse(row.payload_json) }));

async function api(page, method, url, body) {
  return page.evaluate(async ({ method, url, body }) => {
    const response = await fetch(url, { method, headers: body ? { 'Content-Type': 'application/json' } : undefined, body: body ? JSON.stringify(body) : undefined });
    const text = await response.text();
    let json = null;
    try { json = JSON.parse(text); } catch {}
    return { status: response.status, json, text };
  }, { method, url, body });
}

async function waitFor(fn, message, timeout = 10000) {
  const start = Date.now();
  for (;;) {
    const value = await fn();
    if (value) return value;
    if (Date.now() - start > timeout) throw new Error(`timed out: ${message}`);
    await new Promise(resolve => setTimeout(resolve, 150));
  }
}

async function run(profile) {
  const MARK = `${RUN}-${profile.name}`;
  const browser = await chromium.launch({ headless: true });
  const context = await browser.newContext(profile.context);
  const page = await context.newPage();
  const pageErrors = [];
  page.on('pageerror', err => pageErrors.push(err.message));
  const press = (locator) => (profile.touch ? locator.tap() : locator.click());

  async function createCard(fields) {
    const result = await api(page, 'POST', '/api/decisions', {
      context: CONTEXT, urgency: 'week', effort: 'quick', ...fields,
      question: `${fields.question} ${MARK}`, dedupe_key: `${MARK}-${fields.question}`,
    });
    assert.equal(result.status, 201, `create ${fields.question}: ${result.text}`);
    return result.json.card;
  }
  async function cleanup() {
    const listed = await api(page, 'GET', '/api/decisions?status=open');
    for (const card of listed.json?.cards || []) {
      if (card.question.includes(RUN)) await api(page, 'POST', `/api/decisions/${card.id}/cancel`, { reason: 'smoke test cleanup' });
    }
  }
  async function openCard(card) {
    await page.goto(`${baseURL}/app/decision/${card.ref}`, { waitUntil: 'networkidle' });
    await page.waitForFunction(id => document.querySelector(`.decision-card[data-id="${id}"]`), card.id, { timeout: 10000 });
  }
  const textChoice = page.locator('.dq-choice-text');

  try {
    await page.goto(baseURL, { waitUntil: 'networkidle' });
    await cleanup();

    // ---- yes/no: free text is offered and arrives as text, not option 1.
    const yesNo = await createCard({ question: 'Ship on Friday?', kind: 'yes_no' });
    assert.equal(yesNo.allow_custom_answer, true, 'free text is the default');
    await openCard(yesNo);
    assert.equal(await textChoice.count(), 1, 'a yes/no card offers "Write my own answer"');
    await press(textChoice);
    await page.locator('.decision-text').fill('Only after the release notes are reviewed');
    await press(page.locator('.dq-actionbar .dq-review-btn'));
    await page.locator('.dq-review:not(.hidden)').waitFor();
    await press(page.locator('[data-decision-action="review-confirm"]'));
    const answers = await waitFor(() => answersOf(yesNo.id).length ? answersOf(yesNo.id) : null, 'the yes/no text answer');
    assert.deepEqual(answers, [{ option_id: '', option_label: '', text: 'Only after the release notes are reviewed' }]);

    // ---- strict choice: no free text.
    const strict = await createCard({ question: 'Which region?', kind: 'choice', options: [{ label: 'US' }, { label: 'EU' }], allow_custom_answer: false });
    assert.equal(strict.allow_custom_answer, false);
    await openCard(strict);
    assert.equal(await textChoice.count(), 0, 'a strict choice does not offer free text');
    const refused = await api(page, 'POST', `/api/decisions/${strict.id}/answer`, { mode: 'text', text: 'Neither' });
    assert.notEqual(refused.status, 200, `text on a strict choice is refused: ${refused.text}`);

    // ---- "Excluir card": in the "more" menu, never a main button.
    const victim = await createCard({ question: 'Merge the forgotten branch?', kind: 'yes_no' });
    await openCard(victim);
    const decline = page.locator('.dq-later-menu .dq-decline');
    assert.ok(await decline.isHidden(), '"Excluir card" is hidden until the menu opens');
    assert.equal(await page.locator('.dq-actions .dq-decline').count(), 0, 'not a main button');
    await press(page.locator('[data-decision-action="later"]'));
    assert.equal((await decline.textContent()).trim(), 'Excluir card');
    assert.ok(await decline.getAttribute('title'), 'the item has a title');
    await press(decline);
    const modal = page.locator('.confirm-modal');
    await modal.waitFor();
    assert.equal((await modal.locator('.confirm-modal-title').textContent()).trim(), 'Excluir este card?');
    assert.equal((await modal.locator('.confirm-modal-message').textContent()).trim(), 'Ele sai da fila sem resposta.');
    assert.equal((await modal.locator('.confirm-modal-cancel').textContent()).trim(), 'Cancelar');
    assert.equal((await modal.locator('.confirm-modal-confirm').textContent()).trim(), 'Excluir');
    await press(modal.locator('.confirm-modal-cancel'));
    await page.waitForTimeout(400);
    assert.ok(['queued', 'on_desk'].includes(rowOf(victim.id).status), 'Cancelar keeps the card');

    await press(page.locator('[data-decision-action="later"]'));
    await press(decline);
    await press(page.locator('.confirm-modal .confirm-modal-confirm'));
    const row = await waitFor(() => (rowOf(victim.id).declined === 1 ? rowOf(victim.id) : null), 'the card declined');
    assert.equal(row.status, 'cancelled');
    assert.equal(row.cancel_reason, 'excluído pelo usuário na web');
    assert.equal(answersOf(victim.id).length, 0, 'no answer recorded');
    const declined = eventsOf(victim.id).find(e => e.type === 'decision.declined');
    assert.ok(declined, 'decision.declined published');
    assert.equal(declined.payload.message, 'Card excluído pelo usuário: ele optou por não responder.');
    assert.ok(!eventsOf(victim.id).some(e => e.type === 'decision.cancelled'), 'not published as a cancellation');
    const listed = await api(page, 'GET', '/api/decisions?status=declined');
    assert.ok(listed.json.cards.some(c => c.id === victim.id && c.status === 'declined'), 'listed as declined');
    await waitFor(async () => !(await page.locator(`.decision-card[data-id="${victim.id}"]`).count()), 'the card left the screen');

    assert.deepEqual(pageErrors, []);
    await cleanup();
    console.log(`  ${profile.name}: ok`);
  } catch (err) {
    await page.screenshot({ path: `/tmp/decision-decline-smoke-${profile.name}.png` }).catch(() => {});
    await cleanup().catch(() => {});
    throw err;
  } finally {
    await browser.close();
  }
}

const PROFILES = [
  { name: 'desktop', touch: false, context: { viewport: { width: 1366, height: 768 } } },
  { name: 'android', touch: true, context: { ...devices['Pixel 7'], defaultBrowserType: undefined } },
];

(async () => {
  const only = process.env.OPENPOET_E2E_ONLY;
  for (const profile of PROFILES) {
    if (!only || only === profile.name) await run(profile);
  }
  console.log('decision-decline-smoke: ok');
})().catch(err => {
  console.error(err);
  process.exit(1);
});
