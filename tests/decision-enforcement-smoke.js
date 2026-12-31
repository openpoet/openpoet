#!/usr/bin/env node

// Every decision for the person goes through a card, end to end against a
// running instance. A test project and a stopped test session (with a session
// bearer) are written into the instance's database and removed at the end.
//
// Checked: an artifact the session publishes with declared questions becomes
// ONE decision card (source artifact_questions, dedupe key artifact:<id>)
// linked to the artifact, saying how many decisions wait, with "Vou responder
// no Artifact" and "Seguir com as recomendações" (recommended); the card
// screen shows it with a button that opens the artifact; a new version with
// one more question updates the same card; a question answered in the
// artifact updates it too; following the recommendations on the card records
// the recommended option of each pending question in the artifact and leaves
// no open card; a page with a "Decisões" section and no declared question is
// published with the undeclared_decisions warning and makes no card. Runs on
// desktop and on an emulated phone (touch).
//
//   OPENPOET_E2E_URL  instance (default http://localhost:8080)
//   OPENPOET_E2E_DB   its SQLite database (default ./openpoet.db)
//   OPENPOET_E2E_ONLY desktop|android to run one profile

const assert = require('node:assert/strict');
const crypto = require('node:crypto');
const { execFileSync } = require('node:child_process');
const path = require('node:path');
const { chromium, devices } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';
const dbPath = process.env.OPENPOET_E2E_DB || path.join(__dirname, '..', 'openpoet.db');
const RUN = `e2e-enforce-${Date.now()}`;

if (/:8081(\/|$)/.test(baseURL)) {
  console.error(`refusing to run against ${baseURL}: port 8081 is production`);
  process.exit(2);
}

function sql(query) {
  const out = execFileSync('sqlite3', ['-readonly', '-json', dbPath, query], { encoding: 'utf8' });
  return out.trim() ? JSON.parse(out) : [];
}

function write(query) {
  execFileSync('sqlite3', [dbPath, query], { encoding: 'utf8' });
}

function quote(value) {
  return `'${String(value).replace(/'/g, "''")}'`;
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

function createOwner() {
  const projectName = `${RUN}-project`;
  write(`insert into projects (name, path, type) values (${quote(projectName)}, '/tmp/${RUN}', 'local')`);
  const projectID = sql(`select id from projects where name = ${quote(projectName)}`)[0].id;
  const sessionID = `${RUN}-session`;
  const token = `opst1_${sessionID}.${crypto.randomBytes(24).toString('base64url')}`;
  const hash = crypto.createHash('sha256').update(token).digest('hex');
  write(`insert into sessions (id, project_id, status, name, mcp_token_hash) values (${quote(sessionID)}, ${projectID}, 'running', 'enforcement smoke', ${quote(hash)})`);
  return { projectID, sessionID, token };
}

function removeOwner(owner) {
  write(`update decision_cards set project_id = null where project_id = ${owner.projectID}`);
  write(`update artifacts set project_id = null where project_id = ${owner.projectID}`);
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

function pageWithQuestions(mark, extra = '', more = '') {
  return `<!doctype html><html><head><meta charset="utf-8"><title>${mark}</title></head><body>
<h1>Plan ${mark}</h1>${extra}
<script type="application/json" id="openpoet-questions">{"questions":[
 {"id":"Q1","prompt":"Ship it today?","type":"single","recommended":"y","options":[{"id":"y","label":"Yes"},{"id":"n","label":"No"}]},
 {"id":"Q2","prompt":"Which region first?","type":"single","recommended":"eu","options":[{"id":"us","label":"US"},{"id":"eu","label":"EU"}]},${more}
 {"id":"NOTES","prompt":"Anything else?","type":"text"}]}</script>
<section data-openpoet-question="Q1"><button data-openpoet-option="y">Yes</button><button data-openpoet-option="n">No</button></section>
</body></html>`;
}

function artifactCards(artifactID) {
  return sql(`select id, number, status, source, kind, question, options_json, recommended, dedupe_key, cancel_reason from decision_cards where artifact_id = ${quote(artifactID)} and source = 'artifact_questions' order by created_at`);
}

const isOpen = row => ['queued', 'on_desk'].includes(row.status);

async function run(profile, owner) {
  const MARK = `${RUN}-${profile.name}`;
  const browser = await chromium.launch({ headless: true });
  const context = await browser.newContext(profile.context);
  const page = await context.newPage();
  const pageErrors = [];
  page.on('pageerror', err => pageErrors.push(err.message));
  const press = (locator) => (profile.touch ? locator.tap() : locator.click());
  try {
    await page.goto(baseURL, { waitUntil: 'networkidle' });

    // 1. An artifact with declared questions becomes ONE card.
    const created = await api(page, 'POST', '/api/artifacts', { title: `Rollout ${MARK}`, summary: 'Plano de rollout', html: pageWithQuestions(MARK) }, owner.token);
    assert.equal(created.status, 201, `publish: ${created.text}`);
    const artifactID = created.json.id;
    assert.equal(created.json.questions, 3);
    assert.ok(!created.json.undeclared_decisions, 'a page with declared questions is not warned');
    const cards = await waitFor(() => { const rows = artifactCards(artifactID); return rows.length === 1 ? rows : null; }, 'the card of the artifact');
    const card = cards[0];
    assert.equal(card.dedupe_key, `artifact:${artifactID}`);
    assert.equal(card.kind, 'choice');
    assert.ok(card.question.endsWith('(e mais 1 decisão)') && !card.question.includes(MARK), `question ${card.question}`);
    assert.deepEqual(JSON.parse(card.options_json).map(o => [o.id, o.label]), [['artifact', 'Vou responder no Artifact'], ['recommended', 'Seguir com as recomendações']]);
    assert.equal(card.recommended, 'recommended');
    assert.ok(isOpen(card), `status ${card.status}`);

    // The card screen shows it, with the button that opens the artifact.
    await page.goto(`${baseURL}/app/decision/D-${card.number}`, { waitUntil: 'networkidle' });
    const node = page.locator(`.decision-card[data-id="${card.id}"]`);
    await node.waitFor({ state: 'visible', timeout: 10000 });
    await assert.doesNotReject(node.locator('.decision-question').filter({ hasText: '(e mais 1 decisão)' }).waitFor({ timeout: 5000 }));
    await assert.doesNotReject(node.getByText('Seguir com as recomendações').first().waitFor({ timeout: 5000 }));
    const open = node.locator('.decision-read');
    assert.equal((await open.textContent()).trim(), 'Open the artifact');
    await press(open);
    await waitFor(async () => (await page.locator('#artifact-viewer-overlay').isVisible()) &&
      ((await page.locator('#artifact-viewer-name').textContent()) || '').includes(`Rollout ${MARK}`), 'the artifact opens in the viewer');

    // 2. A new version with one more question updates the same card.
    const q3 = '\n {"id":"Q3","prompt":"Which channels?","type":"multi","recommended":["mail","chat"],"options":[{"id":"mail","label":"Mail"},{"id":"chat","label":"Chat"},{"id":"sms","label":"SMS"}]},';
    const updated = await api(page, 'PUT', `/api/artifacts/${artifactID}`, { html: pageWithQuestions(MARK, '<p>v2</p>', q3), base_version: 1 }, owner.token);
    assert.equal(updated.status, 200, `update: ${updated.text}`);
    await waitFor(() => { const rows = artifactCards(artifactID); return rows.length === 1 && rows[0].question.endsWith('(e mais 2 decisões)'); }, 'the card counts the new question');
    assert.equal(artifactCards(artifactID)[0].id, card.id, 'the same card');

    // 3. Q2 answered in the artifact: the same card now counts 2.
    const answered = await api(page, 'PUT', `/api/artifacts/${artifactID}/answers`, { answers: [{ question: 'Q2', options: ['us'] }] });
    assert.ok(answered.status === 200 || answered.status === 201, `answers: ${answered.text}`);
    await waitFor(() => { const rows = artifactCards(artifactID); return rows.length === 1 && rows[0].question.endsWith('(e mais 1 decisão)'); }, 'the card counts what still waits');

    // 4. "Seguir com as recomendações": the recommended options are recorded
    // in the artifact, and no card stays open.
    const onCard = await api(page, 'POST', `/api/decisions/${card.id}/answer`, { option: 'recommended', mode: 'option' });
    assert.equal(onCard.status, 200, `answer the card: ${onCard.text}`);
    const answers = await api(page, 'GET', `/api/artifacts/${artifactID}/annotations?status=all`);
    const list = answers.json?.annotations || answers.json || [];
    const chosen = id => (list.find(a => a.question_id === id)?.answer?.options || []).map(o => o.id).sort().join(',');
    assert.equal(chosen('Q1'), 'y', `Q1 in the artifact: ${answers.text}`);
    assert.equal(chosen('Q2'), 'us', 'Q2 keeps the answer given in the artifact');
    assert.equal(chosen('Q3'), 'chat,mail', `Q3 in the artifact: ${answers.text}`);
    await new Promise(resolve => setTimeout(resolve, 800));
    assert.equal(artifactCards(artifactID).filter(isOpen).length, 0, 'no card stays open');
    assert.equal(artifactCards(artifactID).length, 1, 'no other card was made');

    // 5. Decisions listed without declared questions: a warning, no card.
    const loose = await api(page, 'POST', '/api/artifacts', {
      title: `Loose ${MARK}`, html: `<!doctype html><html><body><h1>Report</h1><h2>Decisões pendentes</h2><p>1. Deploy?</p></body></html>`,
    }, owner.token);
    assert.equal(loose.status, 201, `publish loose: ${loose.text}`);
    assert.equal(loose.json.undeclared_decisions, 'Decisões pendentes');
    await new Promise(resolve => setTimeout(resolve, 800));
    assert.equal(artifactCards(loose.json.id).length, 0, 'no card for undeclared decisions');

    assert.deepEqual(pageErrors, [], `page errors: ${pageErrors.join('; ')}`);
    console.log(`  ✓ ${profile.name}`);
  } finally {
    const listed = await api(page, 'GET', '/api/decisions?status=open', null, owner.token).catch(() => null);
    for (const card of listed?.json?.cards || []) {
      await api(page, 'POST', `/api/decisions/${card.id}/cancel`, { reason: 'e2e cleanup' }, owner.token).catch(() => {});
    }
    await browser.close();
  }
}

(async () => {
  const profiles = [
    { name: 'desktop', context: { viewport: { width: 1280, height: 900 } }, touch: false },
    { name: 'android', context: { ...devices['Pixel 7'] }, touch: true },
  ].filter(profile => !process.env.OPENPOET_E2E_ONLY || profile.name === process.env.OPENPOET_E2E_ONLY);
  const owner = createOwner();
  try {
    console.log('decision enforcement smoke');
    for (const profile of profiles) await run(profile, owner);
  } finally {
    removeOwner(owner);
  }
})().catch(err => {
  console.error(err);
  process.exit(1);
});
