#!/usr/bin/env node

// The decision view end to end, against a running instance: for each card
// kind (choice, yes/no, open, read) a card is created, answered through the
// screen (select, review, confirm), and the answer row and the published
// decision.answered event are read back from the database. Also: nothing
// starts selected, an option tap never sends, the text answer never carries
// an option (a reported bug), background events about other cards do not
// rebuild the card nor take the focus from the field, a shrinking viewport
// (the on-screen keyboard) keeps the field focused and the review button
// reachable, "Later" snoozes, a complement follows the answer, a card closed
// elsewhere keeps the typed text, and the queue opens cards. Runs on desktop
// and on emulated iPhone and Android phones (touch, real taps).
//
//   OPENPOET_E2E_URL  instance (default http://localhost:8080)
//   OPENPOET_E2E_DB   its SQLite database, read only (default ./openpoet.db)
//   OPENPOET_E2E_ONLY desktop|iphone|android to run one profile
//   OPENPOET_E2E_KEEP_QUEUE=1 never put a real queued card on the desk:
//                     /api/decisions/next answers with the desk as it is
//                     (for a check against an instance with real cards)

const assert = require('node:assert/strict');
const { execFileSync } = require('node:child_process');
const path = require('node:path');
const { chromium, devices } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';
const dbPath = process.env.OPENPOET_E2E_DB || path.join(__dirname, '..', 'openpoet.db');
const RUN = `e2e-decision-${Date.now()}`;
const CONTEXT = 'Context long enough for a decision card, written by the smoke test.';

function sql(query) {
  const out = execFileSync('sqlite3', ['-readonly', '-json', dbPath, query], { encoding: 'utf8' });
  return out.trim() ? JSON.parse(out) : [];
}

function quote(value) {
  return `'${String(value).replace(/'/g, "''")}'`;
}

function answersOf(cardId) {
  return sql(`select kind, option_id, option_label, text, from_audio, channel from decision_card_answers where card_id = ${quote(cardId)} order by id`);
}

function eventsOf(cardId) {
  return sql(`select event_type, payload_json from event_outbox where aggregate_id = ${quote(cardId)} order by sequence`)
    .map(row => ({ type: row.event_type, payload: JSON.parse(row.payload_json) }));
}

function statusOf(cardId) {
  return sql(`select status from decision_cards where id = ${quote(cardId)}`)[0]?.status;
}

async function api(page, method, url, body) {
  return page.evaluate(async ({ method, url, body }) => {
    const response = await fetch(url, {
      method,
      headers: body ? { 'Content-Type': 'application/json' } : undefined,
      body: body ? JSON.stringify(body) : undefined,
    });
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
  if (process.env.OPENPOET_E2E_KEEP_QUEUE === '1') {
    // Other features' real popups (AI suggestions) would cover the screen;
    // they are hidden, never answered.
    await context.addInitScript(() => {
      document.addEventListener('DOMContentLoaded', () => {
        const style = document.createElement('style');
        style.textContent = '.ai-suggestions-container { display: none !important; }';
        document.head.appendChild(style);
      });
    });
    await page.route('**/api/decisions/next', async (route) => {
      const desk = await route.fetch({ url: `${baseURL}/api/decisions/desk`, method: 'GET' });
      await route.fulfill({ response: desk });
    });
  }
  const press = (locator) => (profile.touch ? locator.tap() : locator.click());

  async function createCard(fields) {
    const result = await api(page, 'POST', '/api/decisions', {
      context: CONTEXT, kind: 'choice',
      options: [{ label: 'Alpha', consequence: 'first path' }, { label: 'Beta' }, { label: 'Gamma' }], recommended: 1,
      urgency: 'week', effort: 'medium', ...fields,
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

  const reviewButton = page.locator('.dq-actionbar .dq-review-btn');
  const confirmButton = page.locator('[data-decision-action="review-confirm"]');
  const choice = (label) => page.locator('.dq-choice', { hasText: label });
  const textChoice = page.locator('.dq-choice-text');
  const field = page.locator('.decision-text');

  async function reviewAndConfirm(expect) {
    await press(reviewButton);
    await page.locator('.dq-review:not(.hidden)').waitFor();
    const body = await page.locator('.dq-review-body').textContent();
    for (const part of expect) assert.ok(body.includes(part), `review shows "${part}": ${body}`);
    await press(confirmButton);
    await page.locator('.decision-complement').waitFor({ timeout: 10000 });
  }

  try {
    await page.goto(baseURL, { waitUntil: 'networkidle' });
    await cleanup();

    // ---- choice card: nothing selected; option tap selects, never sends.
    const choiceCard = await createCard({ question: 'Which account is right?' });
    await openCard(choiceCard);
    assert.equal(await page.locator('.dq-choice[aria-checked="true"]').count(), 0, 'nothing starts selected');
    assert.ok(await reviewButton.isDisabled(), 'review is disabled with nothing chosen');
    assert.ok(await field.isHidden(), 'the text field is hidden until "Write my own answer"');
    await press(choice('Alpha'));
    assert.equal(answersOf(choiceCard.id).length, 0, 'a tap on an option sends nothing');
    assert.equal(await choice('Alpha').getAttribute('aria-checked'), 'true');
    assert.ok(await reviewButton.isEnabled());
    await press(reviewButton);
    assert.match(await page.locator('.dq-review-body').textContent(), /1\. Alpha[\s\S]*No text will be sent/);
    await press(page.locator('[data-decision-action="review-back"]'));
    assert.equal(answersOf(choiceCard.id).length, 0, 'going back sends nothing');

    // "Write my own answer": the options are unselected, the field focused.
    const marker = await page.locator('.decision-card').evaluate(el => { el.__e2e = 'same-node'; return true; });
    assert.ok(marker);
    await press(textChoice);
    assert.equal(await choice('Alpha').getAttribute('aria-checked'), 'false', 'text and option are exclusive');
    assert.ok(await field.evaluate(el => document.activeElement === el), 'the field takes the focus on tap');
    assert.ok(await reviewButton.isDisabled(), 'review stays disabled with an empty text');
    await page.keyboard.type('   ');
    assert.ok(await reviewButton.isDisabled(), 'whitespace is not an answer');
    await field.fill('');
    const typed = 'É outra conta, o ID é 01B2C3 (ditado pelo teclado)';
    await page.keyboard.type(typed);

    // The reported bug: events about other cards (created and cancelled) while typing.
    const other = await createCard({ question: 'Noise from another session', urgency: 'whenever' });
    await page.waitForTimeout(700);
    await api(page, 'POST', `/api/decisions/${other.id}/cancel`, { reason: 'smoke noise' });
    await page.waitForTimeout(900);
    const state = await page.evaluate(() => {
      const el = document.querySelector('.decision-text');
      return { same: document.querySelector('.decision-card')?.__e2e === 'same-node', focused: document.activeElement === el, value: el?.value };
    });
    assert.ok(state.same, 'background events did not rebuild the card');
    assert.ok(state.focused, 'the field kept the focus through background events');
    assert.equal(state.value, typed, 'the typed text survived background events');

    // The keyboard: the viewport shrinks; the field keeps the focus and the
    // review button stays on screen and hittable.
    const full = page.viewportSize();
    await page.setViewportSize({ width: full.width, height: Math.round(full.height * 0.55) });
    await page.waitForTimeout(300);
    const reach = await page.evaluate(() => {
      const button = document.querySelector('.dq-actionbar .dq-review-btn');
      const r = button.getBoundingClientRect();
      const vv = window.visualViewport;
      const bottom = vv ? vv.offsetTop + vv.height : window.innerHeight;
      const hit = document.elementFromPoint(r.left + r.width / 2, r.top + r.height / 2);
      return { inView: r.top >= 0 && r.bottom <= bottom + 1, hit: hit === button || button.contains(hit), focused: document.activeElement === document.querySelector('.decision-text') };
    });
    assert.ok(reach.inView && reach.hit, `review button reachable with the keyboard up: ${JSON.stringify(reach)}`);
    assert.ok(reach.focused, 'the field kept the focus when the viewport shrank');
    await page.setViewportSize(full);

    // A stray tap on an option while writing selects it (hiding the text)
    // but sends nothing; picking "Write" again brings the same text back.
    await press(choice('Gamma'));
    assert.equal(answersOf(choiceCard.id).length, 0, 'stray option tap sent nothing');
    assert.ok(await field.isHidden());
    await press(textChoice);
    assert.equal(await field.inputValue(), typed, 'the draft is kept while the option was selected');

    await reviewAndConfirm([typed, 'No option will be sent']);
    let answers = answersOf(choiceCard.id);
    assert.equal(answers.length, 1);
    assert.equal(answers[0].option_id, '', 'text answer recorded without an option');
    assert.equal(answers[0].text, typed);
    assert.equal(answers[0].channel, 'web');
    let answered = eventsOf(choiceCard.id).find(e => e.type === 'decision.answered');
    assert.equal(answered.payload.answer.text, typed, 'the published event carries the exact text');
    assert.ok(!answered.payload.answer.option_id, 'the published event carries no option');
    assert.match(await page.locator('.decision-complement-summary').textContent(), /Text: É outra conta/);

    // Complement, through its own review.
    assert.ok(await reviewButton.isDisabled(), 'complement review needs text');
    await press(page.locator('.decision-complement-text'));
    await page.keyboard.type('and tell the finance team');
    await press(reviewButton);
    assert.match(await page.locator('.dq-review-body').textContent(), /and tell the finance team/);
    await press(confirmButton);
    await waitFor(() => answersOf(choiceCard.id).length === 2, 'complement recorded');
    answers = answersOf(choiceCard.id);
    assert.equal(answers[1].kind, 'complement');
    assert.equal(answers[1].text, 'and tell the finance team');
    const complemented = eventsOf(choiceCard.id).find(e => e.type === 'decision.complemented');
    assert.ok(complemented && JSON.stringify(complemented.payload).includes('and tell the finance team'), 'decision.complemented published with the text');

    // ---- choice card answered with an option.
    const optionCard = await createCard({ question: 'Pick a path' });
    await openCard(optionCard);
    await press(choice('Beta'));
    await reviewAndConfirm(['2. Beta', 'No text will be sent']);
    answers = answersOf(optionCard.id);
    assert.equal(answers[0].option_label, 'Beta');
    assert.equal(answers[0].text, '');
    answered = eventsOf(optionCard.id).find(e => e.type === 'decision.answered');
    assert.equal(answered.payload.answer.option_id, answers[0].option_id);
    assert.ok(!answered.payload.answer.text);
    await press(page.locator('[data-decision-action="next"]'));

    // ---- yes/no.
    const yesNo = await createCard({ question: 'Ship it?', kind: 'yes_no', options: [], recommended: undefined });
    await openCard(yesNo);
    assert.equal(await page.locator('.dq-choice[aria-checked="true"]').count(), 0);
    await press(choice('Não'));
    await reviewAndConfirm(['Não']);
    assert.equal(answersOf(yesNo.id)[0].option_id, 'nao');
    assert.equal(eventsOf(yesNo.id).find(e => e.type === 'decision.answered').payload.answer.option_id, 'nao');

    // ---- open: only text.
    const open = await createCard({ question: 'What should the release note say?', kind: 'open', options: [], recommended: undefined });
    await openCard(open);
    assert.equal(await page.locator('.dq-choice').count(), 1, 'an open card offers only the text answer');
    await press(textChoice);
    await page.keyboard.type('Say that decisions are safer on phones.');
    await reviewAndConfirm(['Say that decisions are safer on phones.']);
    assert.equal(answersOf(open.id)[0].text, 'Say that decisions are safer on phones.');
    assert.equal(eventsOf(open.id).find(e => e.type === 'decision.answered').payload.answer.text, 'Say that decisions are safer on phones.');

    // ---- read: the document button, then a text answer.
    const read = await createCard({ question: 'Read the incident note', kind: 'read', options: [], recommended: undefined, link: 'https://example.com/note', read_minutes: 5 });
    await openCard(read);
    assert.equal(await page.locator('.decision-read').count(), 1, 'a read card shows its document');
    await press(textChoice);
    await page.keyboard.type('Read it, all good.');
    await reviewAndConfirm(['Read it, all good.']);
    assert.equal(answersOf(read.id)[0].text, 'Read it, all good.');

    // ---- Later.
    const later = await createCard({ question: 'Decide next week' });
    await openCard(later);
    await press(page.locator('[data-decision-action="later"]'));
    await press(page.locator('[data-decision-action="snooze"][data-minutes="60"]'));
    await waitFor(() => statusOf(later.id) === 'snoozed', 'card snoozed');
    assert.ok(eventsOf(later.id).some(e => e.type === 'decision.snoozed'));

    // ---- a card closed elsewhere while typing keeps the text.
    const closed = await createCard({ question: 'Closed elsewhere' });
    await openCard(closed);
    await press(textChoice);
    await page.keyboard.type('text I must not lose');
    await api(page, 'POST', `/api/decisions/${closed.id}/cancel`, { reason: 'closed elsewhere by the smoke test' });
    await page.locator('.dq-banner:not(.hidden)').waitFor({ timeout: 10000 });
    assert.equal(await field.inputValue(), 'text I must not lose');
    assert.ok(await reviewButton.isDisabled(), 'a closed card cannot be answered');
    assert.equal(answersOf(closed.id).length, 0);

    // ---- queue: lists open cards and opens one.
    const queued = await createCard({ question: 'In the queue' });
    await press(page.locator('[data-decision-action="queue"]'));
    await press(page.locator('.decision-queue-open', { hasText: queued.ref }).first());
    await page.waitForFunction(id => document.querySelector(`.decision-card[data-id="${id}"]`), queued.id, { timeout: 10000 });
    assert.ok(await page.locator('.decision-card').isVisible(), 'the opened card is visible');

    // ---- a long card: title whole, page scrolls, action bar on screen.
    const longText = `${MARK} ${'A long session question that does not fit the card title. '.repeat(6)}end of the full question.`;
    const long = await api(page, 'POST', '/api/decisions', {
      question: `${longText.slice(0, 198)}…`, kind: 'choice', urgency: 'whenever', effort: 'quick',
      context: `${longText}\n\n${'More context. '.repeat(15)}`,
      options: [1, 2, 3, 4, 5].map(n => ({ label: `Option ${n}`, consequence: `What option ${n} does, described at some length. ${MARK}` })),
      dedupe_key: `${MARK}-long`,
    });
    assert.equal(long.status, 201, long.text);
    await openCard(long.json.card);
    assert.match(await page.locator('.decision-question').textContent(), /end of the full question/);
    const layout = await page.evaluate(() => {
      const scroll = document.querySelector('.dq-scroll');
      const bar = document.querySelector('.dq-actionbar').getBoundingClientRect();
      return { scrolls: scroll.scrollHeight > scroll.clientHeight, barInView: bar.top >= 0 && bar.bottom <= window.innerHeight + 1 };
    });
    assert.ok(layout.scrolls && layout.barInView, `long card scrolls with the bar on screen: ${JSON.stringify(layout)}`);
    await page.locator('.dq-scroll').evaluate(el => { el.scrollTop = el.scrollHeight; });
    await press(choice('Option 5'));
    await reviewAndConfirm(['5. Option 5']);
    assert.equal(answersOf(long.json.card.id)[0].option_label, 'Option 5');

    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    assert.ok(overflow <= 1, `no horizontal scroll (${overflow})`);
    assert.deepEqual(pageErrors, []);
    await cleanup();
    console.log(`  ${profile.name}: ok`);
  } catch (err) {
    await page.screenshot({ path: `/tmp/decision-smoke-${profile.name}.png` }).catch(() => {});
    await cleanup().catch(() => {});
    throw err;
  } finally {
    await browser.close();
  }
}

const PROFILES = [
  { name: 'desktop', touch: false, context: { viewport: { width: 1366, height: 768 } } },
  { name: 'iphone', touch: true, context: { ...devices['iPhone 13'], defaultBrowserType: undefined } },
  { name: 'android', touch: true, context: { ...devices['Pixel 7'], defaultBrowserType: undefined } },
];

(async () => {
  const only = process.env.OPENPOET_E2E_ONLY;
  for (const profile of PROFILES) {
    if (!only || only === profile.name) await run(profile);
  }
  console.log('decision-queue-smoke: ok');
})().catch(err => {
  console.error(err);
  process.exit(1);
});
