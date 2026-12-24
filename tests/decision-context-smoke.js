#!/usr/bin/env node

// The decision card's "Ask for more context", "Skip", decks and star, end to
// end against a running instance, on desktop and on emulated iPhone and
// Android phones (touch, real taps, a synthetic swipe).
//
// A test project and a test session (with a session bearer) are written into
// the instance's database so the cards have an owner that can be asked; both
// are removed at the end. The session is not running, so the request is
// recorded as not delivered, which the card must say.
//
// Checked: the context choice says it does not decide and the text answer
// says it closes the card; the request leaves no answer row and publishes
// decision.context_requested and never decision.answered; the card waits
// (waiting deck) and comes back when its owner acknowledges and updates it
// (link and reply shown, links clickable and opened in a new tab, a card
// still answerable through the usual decision.answered); a text answer that
// reads like a question is offered as a context request in the review; a
// context and link change while the card is open is applied in place without
// losing the selected option; Skip puts the card at the back, Undo and "‹"
// bring it back; a left swipe skips and a short or vertical one does not;
// the star marks the card important.
//
//   OPENPOET_E2E_URL  instance (default http://localhost:8080)
//   OPENPOET_E2E_DB   its SQLite database (default ./openpoet.db)
//   OPENPOET_E2E_ONLY desktop|iphone|android to run one profile

const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const { execFileSync } = require('node:child_process');
const path = require('node:path');
const { chromium, devices } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';
const dbPath = process.env.OPENPOET_E2E_DB || path.join(__dirname, '..', 'openpoet.db');
const RUN = `e2e-context-${Date.now()}`;
const CONTEXT = 'Context long enough for a decision card, written by the context smoke test.';

function sql(query) {
  const out = execFileSync('sqlite3', ['-readonly', '-json', dbPath, query], { encoding: 'utf8' });
  return out.trim() ? JSON.parse(out) : [];
}

function write(query) {
  execFileSync('sqlite3', ['-cmd', '.timeout 5000', dbPath, query], { encoding: 'utf8' });
}

function quote(value) {
  return `'${String(value).replace(/'/g, "''")}'`;
}

function cardRow(id) {
  return sql(`select status, context_request, context_delivery, context_returned_at, context_return_reason, skip_count,
    skipped_at, important, link_url from decision_cards where id = ${quote(id)}`)[0];
}

function answersOf(id) {
  return sql(`select kind, option_id, text from decision_card_answers where card_id = ${quote(id)} order by id`);
}

function eventTypes(id) {
  return sql(`select event_type from event_outbox where aggregate_id = ${quote(id)} order by sequence`).map(row => row.event_type);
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

// A project and an open session with a session bearer, so cards can be owned
// by a session and updated by it. A card of a closed session never reaches
// the desk.
function createOwner() {
  const projectName = `${RUN}-project`;
  write(`insert into projects (name, path, type) values (${quote(projectName)}, '/tmp/${RUN}', 'local')`);
  const projectID = sql(`select id from projects where name = ${quote(projectName)}`)[0].id;
  const sessionID = `${RUN}-session`;
  const token = `opst1_${sessionID}.${crypto.randomBytes(24).toString('base64url')}`;
  const hash = crypto.createHash('sha256').update(token).digest('hex');
  write(`insert into sessions (id, project_id, status, name, mcp_token_hash) values (${quote(sessionID)}, ${projectID}, 'running', 'context smoke', ${quote(hash)})`);
  return { projectID, sessionID, token };
}

function removeOwner(owner) {
  write(`update decision_cards set project_id = null where project_id = ${owner.projectID}`);
  write(`delete from sessions where id = ${quote(owner.sessionID)}`);
  write(`delete from projects where id = ${owner.projectID}`);
}

async function api(page, method, url, body, token) {
  return page.evaluate(async ({ method, url, body, token }) => {
    const headers = {};
    if (body) headers['Content-Type'] = 'application/json';
    if (token) headers.Authorization = `Bearer ${token}`;
    const response = await fetch(url, { method, headers, body: body ? JSON.stringify(body) : undefined });
    const text = await response.text();
    let json = null;
    try { json = JSON.parse(text); } catch {}
    return { status: response.status, json, text };
  }, { method, url, body, token });
}

async function run(profile, owner) {
  const MARK = `${RUN}-${profile.name}`;
  const browser = await chromium.launch({ headless: true });
  const context = await browser.newContext(profile.context);
  const page = await context.newPage();
  const pageErrors = [];
  page.on('pageerror', err => pageErrors.push(err.message));
  const press = (locator) => (profile.touch ? locator.tap() : locator.click());

  async function createCard(fields, asSession = true) {
    const result = await api(page, 'POST', '/api/decisions', {
      context: CONTEXT, kind: 'choice',
      options: [{ label: 'Alpha', consequence: 'first path' }, { label: 'Beta' }],
      urgency: 'week', effort: 'medium', ...fields,
      question: `${fields.question} ${MARK}`, dedupe_key: `${MARK}-${fields.question}`,
    }, asSession ? owner.token : undefined);
    assert.equal(result.status, 201, `create ${fields.question}: ${result.text}`);
    return result.json.card;
  }

  async function update(card, body) {
    const result = await api(page, 'PATCH', `/api/decisions/${card.id}`, body, owner.token);
    assert.equal(result.status, 200, `update ${card.ref}: ${result.text}`);
    return result.json;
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

  const shownID = () => page.evaluate(() => document.querySelector('.decision-card')?.dataset.id || '');
  const reviewButton = page.locator('.dq-actionbar .dq-review-btn');
  const confirmButton = page.locator('[data-decision-action="review-confirm"]');
  const choice = (label) => page.locator('.dq-choice', { hasText: label });
  const contextChoice = page.locator('.dq-choice-context');

  try {
    await page.goto(baseURL, { waitUntil: 'networkidle' });

    // ---- Ask for more context: the choice, the review, the request.
    const asked = await createCard({ question: 'Which billing account' });
    await openCard(asked);
    assert.ok(await contextChoice.isVisible(), 'the context choice is offered');
    assert.match(await contextChoice.textContent(), /Does not decide/);
    assert.match(await page.locator('.dq-choice-text').textContent(), /Decides and closes the card/);
    await press(contextChoice);
    await page.locator('.decision-context-text').fill('Send me the link to the billing console');
    assert.equal((await reviewButton.textContent()).trim(), 'Review request');
    await press(reviewButton);
    await page.locator('.dq-review:not(.hidden)').waitFor();
    const review = await page.locator('.dq-review-body').textContent();
    for (const part of ['asking', 'This is not your answer', 'comes back', '30 minutes', '24 hours']) {
      assert.ok(review.includes(part), `the review says "${part}": ${review}`);
    }
    assert.equal((await confirmButton.textContent()).trim(), 'Send context request');
    await press(confirmButton);
    await waitFor(() => cardRow(asked.id)?.status === 'snoozed', 'the card waits for context');
    assert.equal(cardRow(asked.id).context_request, 'Send me the link to the billing console');
    assert.deepEqual(answersOf(asked.id), [], 'a context request is not an answer');
    assert.ok(eventTypes(asked.id).includes('decision.context_requested'));
    assert.ok(!eventTypes(asked.id).includes('decision.answered'));
    // The session is not running: the request is recorded as not delivered.
    await waitFor(() => cardRow(asked.id)?.context_delivery === 'failed', 'delivery recorded as failed');
    await waitFor(async () => (await shownID()) !== asked.id, 'the card left the desk');

    // The waiting deck lists it.
    await press(page.locator('.dq-deck[data-deck="waiting"]'));
    await page.locator('.decision-queue-item', { hasText: asked.question }).waitFor();
    assert.match(await page.locator('.decision-queue-item', { hasText: asked.question }).textContent(), /waiting for context/);
    await press(page.locator('.dq-deck[data-deck="waiting"]'));

    // The owner acknowledges, then brings the link and a reply: it comes back.
    let updated = await update(asked, { received: true });
    assert.equal(updated.status, 'snoozed');
    updated = await update(asked, {
      link: 'https://console.example.com/billing',
      context_reply: 'Here it is: https://console.example.com/billing/accounts. Create the account and tell me its id.',
    });
    assert.equal(updated.status, 'queued');
    assert.equal(cardRow(asked.id).context_return_reason, 'updated');
    await openCard(asked);
    const status = page.locator('.dq-context-status.returned');
    await status.waitFor();
    assert.match(await status.textContent(), /came back with new context/);
    const replyLink = status.locator('a.decision-link');
    assert.equal(await replyLink.getAttribute('href'), 'https://console.example.com/billing/accounts');
    assert.equal(await replyLink.getAttribute('target'), '_blank');
    assert.match(await replyLink.getAttribute('rel'), /noopener/);
    assert.match(await page.locator('.decision-read').textContent(), /Open the link/);
    // It is still answered the usual way, and the answer is the contract.
    await press(choice('Alpha'));
    await press(reviewButton);
    await page.locator('.dq-review:not(.hidden)').waitFor();
    await press(confirmButton);
    await waitFor(() => cardRow(asked.id)?.status === 'answered', 'answered after the context');
    assert.ok(eventTypes(asked.id).includes('decision.answered'));
    assert.equal(answersOf(asked.id)[0].option_id, '1');
    await press(page.locator('[data-decision-action="next"]'));

    // ---- A text answer that reads like a question is offered as a request.
    const typed = await createCard({ question: 'Which region' });
    await openCard(typed);
    await press(page.locator('.dq-choice-text'));
    await page.locator('.decision-text').fill('Which regions does the contract allow?');
    await press(reviewButton);
    await page.locator('.dq-review:not(.hidden)').waitFor();
    assert.match(await page.locator('.dq-review-body').textContent(), /This answers the card and closes it/);
    await press(page.locator('[data-decision-action="review-as-context"]'));
    assert.match(await page.locator('.dq-review-body').textContent(), /This is not your answer/);
    await press(confirmButton);
    await waitFor(() => cardRow(typed.id)?.status === 'snoozed', 'sent as a context request');
    assert.deepEqual(answersOf(typed.id), []);

    // ---- A change while the card is open is applied in place.
    const live = await createCard({ question: 'Live update' });
    await openCard(live);
    await press(choice('Beta'));
    await update(live, { context: `${CONTEXT} Console: https://console.example.com/live`, link: 'https://console.example.com/live' });
    await page.waitForFunction(() => document.querySelector('.decision-context a.decision-link'), null, { timeout: 10000 });
    assert.equal(await choice('Beta').getAttribute('aria-checked'), 'true', 'the selected option stays');
    assert.equal(await page.locator('.decision-card').count(), 1);

    // ---- Skip, Undo and "‹".
    const first = await createCard({ question: 'Skip me' }, false);
    await createCard({ question: 'Next after skip' }, false);
    await openCard(first);
    await press(page.locator('.dq-actionbar .dq-skip'));
    await waitFor(async () => (await shownID()) !== first.id, 'skip shows another card');
    await waitFor(() => cardRow(first.id)?.skip_count === 1 && cardRow(first.id)?.skipped_at, 'the skip is recorded');
    await page.locator('.dq-undo:not(.hidden)').waitFor();
    await press(page.locator('[data-decision-action="undo"]'));
    await waitFor(async () => (await shownID()) === first.id, 'undo brings the card back');
    await press(page.locator('.dq-actionbar .dq-skip'));
    await waitFor(async () => (await shownID()) !== first.id, 'skipped again');
    await press(page.locator('[data-decision-action="prev"]'));
    await waitFor(async () => (await shownID()) === first.id, '"‹" goes back to it');

    // ---- Star.
    await press(page.locator('[data-decision-action="star"]'));
    await waitFor(() => cardRow(first.id)?.important === 1, 'starred');
    await page.waitForFunction(() => document.querySelector('[data-decision-action="star"]')?.getAttribute('aria-pressed') === 'true', null, { timeout: 5000 });

    // ---- Swipe (touch screens): short and vertical moves do nothing.
    if (profile.touch) {
      // Moves are spaced 30 ms apart like a finger, so a short move is not
      // read as a flick.
      const swipe = async (dx, dy) => page.evaluate(async ({ dx, dy }) => {
        const target = document.querySelector('.decision-card .decision-question');
        const box = target.getBoundingClientRect();
        const x = box.left + box.width * 0.7;
        const y = box.top + box.height / 2;
        const fire = (type, cx, cy) => target.dispatchEvent(new PointerEvent(type, {
          pointerType: 'touch', pointerId: 7, clientX: cx, clientY: cy, bubbles: true, isPrimary: true,
        }));
        fire('pointerdown', x, y);
        for (let i = 1; i <= 8; i++) {
          await new Promise(resolve => setTimeout(resolve, 30));
          fire('pointermove', x + (dx * i) / 8, y + (dy * i) / 8);
        }
        fire('pointerup', x + dx, y + dy);
      }, { dx, dy });
      const width = await page.evaluate(() => document.querySelector('.decision-card').offsetWidth);
      await swipe(-width * 0.15, 0);
      await swipe(-10, 200);
      await page.waitForTimeout(800);
      assert.equal(await shownID(), first.id, 'a short or vertical move does not skip');
      await swipe(-width * 0.6, 4);
      await waitFor(async () => (await shownID()) !== first.id, 'a left swipe skips');
      await waitFor(() => cardRow(first.id)?.skip_count >= 2, 'the swipe is a skip');
    }

    // ---- Decks.
    await press(page.locator('.dq-deck[data-deck="quick"]'));
    await page.waitForFunction(() => document.querySelector('.dq-deck[data-deck="quick"]')?.getAttribute('aria-pressed') === 'true', null, { timeout: 5000 });
    await press(page.locator('.dq-deck[data-deck="all"]'));

    const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
    assert.ok(overflow <= 1, `no horizontal scroll (${overflow})`);
    assert.deepEqual(pageErrors, []);
    await cleanup();
    console.log(`  ${profile.name}: ok`);
  } catch (err) {
    await page.screenshot({ path: `/tmp/decision-context-smoke-${profile.name}.png` }).catch(() => {});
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
  const owner = createOwner();
  try {
    const only = process.env.OPENPOET_E2E_ONLY;
    for (const profile of PROFILES) {
      if (!only || only === profile.name) await run(profile, owner);
    }
  } finally {
    removeOwner(owner);
  }
  console.log('decision-context-smoke: ok');
})().catch(err => {
  console.error(err);
  process.exit(1);
});
