#!/usr/bin/env node

// The decision queue view against a running dev instance: cards come to the
// desk in queue order (urgency, deadline, effort), an urgent card takes the
// desk, an option answers the card, "Other / I'll explain" answers with text,
// a complement follows the answer, "Later" snoozes, the quick-only filter and
// the queue panel work, and a /app/decision/D-N link opens that card. Runs at
// desktop and phone width.

const assert = require('node:assert/strict');
const { chromium } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';
const MARK = `e2e-decision-${Date.now()}`;
const CONTEXT = 'Context long enough for a decision card, written by the smoke test.';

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

async function createCard(page, fields) {
  const result = await api(page, 'POST', '/api/decisions', {
    context: CONTEXT, kind: 'choice',
    options: [{ label: 'Alpha', consequence: 'first path' }, { label: 'Beta' }], recommended: 2,
    urgency: 'week', effort: 'medium', ...fields,
    question: `${fields.question} ${MARK}`, dedupe_key: `${MARK}-${fields.question}`,
  });
  assert.ok(result.status === 201, `create ${fields.question}: ${result.status} ${result.text}`);
  return result.json.card;
}

async function cleanup(page) {
  const listed = await api(page, 'GET', '/api/decisions?status=open');
  for (const card of listed.json?.cards || []) {
    if (card.question.includes(MARK)) {
      await api(page, 'POST', `/api/decisions/${card.id}/cancel`, { reason: 'smoke test cleanup' });
    }
  }
}

async function run(viewport) {
  const browser = await chromium.launch({ headless: true });
  const page = await browser.newPage({ viewport });
  const pageErrors = [];
  page.on('pageerror', err => pageErrors.push(err.message));
  try {
    await page.goto(baseURL, { waitUntil: 'networkidle' });
    // Cards already open in this instance would come first.
    const before = await api(page, 'GET', '/api/decisions?status=open');
    assert.equal((before.json?.cards || []).filter(c => !c.question.includes(MARK)).length, 0, 'the smoke test needs an empty decision queue');

    const slow = await createCard(page, { question: 'Slow one', effort: 'long', urgency: 'today' });
    const quick = await createCard(page, { question: 'Quick one', effort: 'quick', urgency: 'today' });
    const open = await createCard(page, { question: 'Open one', kind: 'open', options: [], recommended: undefined, urgency: 'whenever', effort: 'quick' });

    await page.locator(viewport.width < 700 ? '.mobile-nav-item[data-view="decisions"]' : '.nav-item[data-view="decisions"]').click();
    const question = page.locator('.decision-card .decision-question');
    await question.waitFor({ timeout: 10000 });
    assert.match(await question.textContent(), /Quick one/, 'quick card of the same urgency comes first');
    assert.match(await page.locator('.decision-option.recommended').textContent(), /Beta/);
    assert.ok(new URL(page.url()).searchParams.get('view') === 'decisions');

    // An urgent card takes the desk at once (WebSocket refresh).
    const urgent = await createCard(page, { question: 'Urgent one', urgency: 'now', blocked: 'the smoke test', effort: 'quick' });
    await page.waitForFunction(m => document.querySelector('.decision-card .decision-question')?.textContent.includes('Urgent one'), MARK, { timeout: 10000 });
    assert.ok(await page.locator('.decision-card.urgency-now').count() === 1);

    // Answer by option: the next card comes up and a complement can follow.
    await page.locator('.decision-option', { hasText: 'Alpha' }).click();
    await page.locator('.decision-complement').waitFor({ timeout: 10000 });
    await page.waitForFunction(() => document.querySelector('.decision-card .decision-question')?.textContent.includes('Quick one'), null, { timeout: 10000 });
    await page.locator('.decision-complement-text').fill('complement from the smoke test');
    await page.locator('[data-decision-action="send-complement"]').click();
    await page.waitForFunction(() => !document.querySelector('.decision-complement'), null, { timeout: 10000 });
    const answered = await api(page, 'GET', `/api/decisions/${urgent.ref}`);
    assert.equal(answered.json.status, 'answered');
    assert.equal(answered.json.answers[0].option_label, 'Alpha');
    assert.equal(answered.json.answers[0].channel, 'web');
    assert.equal(answered.json.answers[1].kind, 'complement');

    // "Other / I'll explain" answers with text.
    await page.locator('.decision-other').click();
    await page.locator('.decision-text').fill('neither, explained by the smoke test');
    await page.locator('[data-decision-action="send-text"]').click();
    await page.waitForFunction(() => !document.querySelector('.decision-card .decision-question')?.textContent.includes('Quick one'), null, { timeout: 10000 });
    const explained = await api(page, 'GET', `/api/decisions/${quick.ref}`);
    assert.equal(explained.json.answers[0].text, 'neither, explained by the smoke test');
    assert.equal(explained.json.answers[0].option_id || '', '');
    await page.locator('[data-decision-action="close-complement"]').click();

    // Quick only: the open quick card comes up before the slow one.
    await page.locator('[data-decision-action="quick"]').click();
    await page.waitForFunction(() => document.querySelector('.decision-card .decision-question')?.textContent.includes('Open one'), null, { timeout: 10000 });
    assert.ok(await page.locator('.decision-text').count() === 1, 'a card without options shows the text field');
    await page.locator('[data-decision-action="snooze"][data-minutes="60"]').click();
    await page.waitForFunction(() => /No quick decisions left|Nothing to decide/.test(document.querySelector('.decision-stage')?.textContent || ''), null, { timeout: 10000 });
    assert.equal((await api(page, 'GET', `/api/decisions/${open.ref}`)).json.status, 'snoozed');
    await page.locator('[data-decision-action="quick"]').click();

    // The queue panel opens a card by number; a link path does too.
    await page.locator('[data-decision-action="queue"]').click();
    await page.locator('.decision-queue-open', { hasText: slow.ref }).first().waitFor({ timeout: 10000 });
    await page.goto(`${baseURL}/app/decision/${open.ref}`, { waitUntil: 'networkidle' });
    await page.waitForFunction(() => document.querySelector('.decision-card .decision-question')?.textContent.includes('Open one'), null, { timeout: 10000 });
    assert.equal(new URL(page.url()).searchParams.get('decision'), open.ref);

    // A cut title shows whole (the full text is the context's first
    // paragraph), and with "Other" open on a tall card the send button can
    // still be reached: the layout scrolls instead of clipping.
    const longText = `${MARK} ${'A long session question that does not fit the card title. '.repeat(6)}end of the full question.`;
    const long = (await api(page, 'POST', '/api/decisions', {
      question: `${longText.slice(0, 198)}…`, kind: 'choice', urgency: 'whenever', effort: 'quick',
      context: `${longText}\n\nSession "smoke" is stopped waiting for this answer.`,
      options: [1, 2, 3, 4, 5].map(n => ({ label: `Option ${n}`, consequence: `What option ${n} does, described at some length. ${MARK}` })),
      dedupe_key: `${MARK}-long`,
    }));
    assert.equal(long.status, 201, long.text);
    await page.goto(`${baseURL}/app/decision/${long.json.card.ref}`, { waitUntil: 'networkidle' });
    await page.waitForFunction(() => document.querySelector('.decision-card .decision-question')?.textContent.includes('end of the full question'), null, { timeout: 10000 });
    assert.ok(!(await page.locator('.decision-context').textContent()).includes('end of the full question'), 'the full question is not repeated in the context');
    const title = await page.locator('.decision-question').evaluate(el => ({ sw: el.scrollWidth, cw: el.clientWidth, sh: el.scrollHeight, ch: el.clientHeight }));
    assert.ok(title.sw <= title.cw + 1 && title.sh <= title.ch + 1, `title is not clipped: ${JSON.stringify(title)}`);
    await page.locator('.decision-other').click();
    const send = page.locator('.decision-send');
    await send.waitFor();
    const reach = await send.evaluate(el => {
      const r = el.getBoundingClientRect();
      const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
      const layout = document.querySelector('.decision-layout');
      return { inView: r.top >= 0 && r.bottom <= window.innerHeight, hit: hit === el || el.contains(hit), scrolls: layout.scrollHeight > layout.clientHeight };
    });
    assert.ok(reach.scrolls, 'the tall card overflows the viewport in this test');
    assert.ok(reach.inView && reach.hit, `send button is reachable after opening Other: ${JSON.stringify(reach)}`);
    // The footer at the very bottom is reachable by scrolling, too.
    await page.locator('.decision-layout').evaluate(el => { el.scrollTop = el.scrollHeight; });
    const footerHit = await page.locator('.decision-footer .btn').last().evaluate(el => {
      const r = el.getBoundingClientRect();
      return document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2) === el;
    });
    assert.ok(footerHit, 'the last footer button can be scrolled into view');
    await page.locator('.decision-text').fill('answer from the long card');
    await send.click();
    await page.waitForFunction(() => document.querySelector('.decision-complement'), null, { timeout: 10000 });
    assert.equal((await api(page, 'GET', `/api/decisions/${long.json.card.ref}`)).json.answers[0].text, 'answer from the long card');

    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    assert.ok(overflow <= 1, `no horizontal scroll at ${viewport.width}px (overflow ${overflow})`);
    assert.deepEqual(pageErrors, []);

    await cleanup(page);
  } catch (err) {
    await cleanup(page).catch(() => {});
    throw err;
  } finally {
    await browser.close();
  }
}

(async () => {
  await run({ width: 1366, height: 700 });
  await run({ width: 390, height: 664 });
  console.log('decision-queue-smoke: ok');
})().catch(err => {
  console.error(err);
  process.exit(1);
});
