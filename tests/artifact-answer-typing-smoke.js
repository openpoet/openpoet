#!/usr/bin/env node

// What the user types into an answer of an artifact is never lost, against a
// running dev instance. The Answers panel is redrawn for reasons that have
// nothing to do with the typing (a timer of the viewer, a note made by someone
// else, an answer saved in another tab). A redraw used to replace the text
// field, and everything typed after it went nowhere.
//
// Every case runs and reports on its own, so one run on an older build shows
// which of them fail there.
//
//   OPENPOET_E2E_CASES=timer,note   only these cases
//   OPENPOET_E2E_REPS=20            repeat each case

const assert = require('node:assert/strict');
const { chromium } = require('playwright');

const baseURL = process.env.OPENPOET_E2E_URL || 'http://localhost:8080';
const REPS = Number(process.env.OPENPOET_E2E_REPS || 1);
const CASE_LIMIT = 90000;
const ONLY = (process.env.OPENPOET_E2E_CASES || '').split(',').filter(Boolean);

const A = 'Validate in staging first';
const B = ', then tell the team';

const declared = {
  questions: [
    { id: 'D1', prompt: 'What do we call it?', type: 'single', recommended: 'b', options: [{ id: 'a', label: 'Routine' }, { id: 'b', label: 'Automation' }] },
    { id: 'NOTES', prompt: 'Anything else?', type: 'text' },
  ],
};
const html = (title = 'Decisions') => `<!doctype html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1"><title>${title}</title></head>
<body><h1 id="t">${title}</h1>
<section data-openpoet-question="D1"><h2>What do we call it?</h2><button data-openpoet-option="a">Routine</button><button data-openpoet-option="b">Automation</button></section>
<section data-openpoet-question="NOTES"><h2>Anything else?</h2><button data-openpoet-answer>Write an answer</button></section>
<script type="application/json" id="openpoet-questions">${JSON.stringify(declared)}</script></body></html>`;

// Runs before the page's scripts. With hold, the viewer's own 1500 ms timer
// waits for __release() instead of the clock, so a case decides when it fires.
// Also records which notes the frame said it placed.
function instrument(hold) {
  const set = window.setTimeout.bind(window);
  const clear = window.clearTimeout.bind(window);
  const held = new Map();
  let next = 1e9;
  window.__fired = 0;
  window.setTimeout = (fn, ms, ...args) => {
    if (ms !== 1500 || !/artifact-viewer\.js/.test(new Error().stack)) return set(fn, ms, ...args);
    const fire = () => { fn(); window.__fired++; };
    if (!hold) return set(fire, ms);
    held.set(++next, fire);
    return next;
  };
  window.clearTimeout = id => { if (!held.delete(id)) clear(id); };
  window.__release = () => {
    const due = [...held.values()];
    held.clear();
    due.forEach(fn => fn());
  };
  window.__placed = new Set();
  window.addEventListener('message', e => {
    if (e.data?.source === 'openpoet-artifact-bridge' && e.data.type === 'anchors') window.__placed = new Set(e.data.found);
  });
}

async function api(page, method, path, body) {
  const result = await page.evaluate(async ({ method, path, body }) => {
    const response = await fetch(path, {
      method,
      headers: body ? { 'Content-Type': 'application/json' } : undefined,
      body: body ? JSON.stringify(body) : undefined,
      signal: AbortSignal.timeout(20000),
    });
    return { status: response.status, json: await response.json().catch(() => null) };
  }, { method, path, body });
  assert.ok(result.status < 300, `${method} ${path}: HTTP ${result.status} ${JSON.stringify(result.json)}`);
  return result.json;
}

// One artifact open in the viewer, in a browser context of its own.
async function openCase(browser, { hold = true, context = {} } = {}) {
  const ctx = await browser.newContext({ viewport: { width: 1366, height: 900 }, ...context });
  const page = await ctx.newPage();
  page.setDefaultTimeout(20000);
  // A case that fails leaves requests it was holding. What its handlers do after
  // that must not end the run; a request really left unanswered fails its case.
  const route = page.route.bind(page);
  page.route = (url, handler, options) => route(url, async request => {
    try { await handler(request); } catch { /* the page, or the route, is gone */ }
  }, options);
  const pageErrors = [];
  page.on('pageerror', err => pageErrors.push(err.message));
  await page.addInitScript(instrument, hold);
  await page.goto(baseURL, { waitUntil: 'networkidle' });
  await page.waitForFunction(() => window.artifactViewer);
  const id = (await api(page, 'POST', '/api/artifacts', { title: 'E2E answer typing', html: html(), session_id: `e2e-typing-${Date.now()}` })).id;
  const frame = page.frameLocator('#artifact-viewer-frame');
  const card = question => page.locator(`#artifact-panel-answers .artifact-question[data-question-id="${question}"]`);

  const t = {
    page, id, frame, card,
    field: question => card(question).locator('textarea'),
    api: (method, path, body) => api(page, method, path, body),
    async open() {
      await page.evaluate(i => { window.artifactViewer.open(i); }, id); // not awaited: the wait below has a limit
      await page.waitForFunction(() => window.artifactViewer._bridgeReady && window.artifactViewer._questions.length > 0);
    },
    reached: version => page.waitForFunction(v => window.artifactViewer._version === v && window.artifactViewer._bridgeReady && window.artifactViewer._questions.length > 0, version),
    // Runs `meanwhile` after the viewer made its answers request of a method and
    // before the server gets it, then waits for the viewer to be done with it.
    async during(method, start, meanwhile) {
      const answers = /\/api\/artifacts\/[^/]+\/answers/;
      let release;
      const gate = new Promise(resolve => { release = resolve; });
      await page.route(answers, async route => {
        if (route.request().method() === method) await gate;
        await route.continue();
      });
      try {
        const requested = page.waitForRequest(request => answers.test(request.url()) && request.method() === method);
        await Promise.all([requested, start()]);
        await meanwhile();
        const answered = page.waitForResponse(response => answers.test(response.url()) && response.request().method() === method);
        release();
        assert.ok((await answered).ok(), `${method} answers: accepted`);
      } finally {
        release();
        await page.unroute(answers);
      }
      // Before the fix there is no mark of the viewer being done: give it time.
      await page.waitForFunction(() => !window.artifactViewer._writing);
      if (await page.evaluate(() => window.artifactViewer._writing === undefined)) await page.waitForTimeout(500);
    },
    // Starts a read of the annotations whose answer, already given by the
    // server, reaches the viewer only with deliver().
    async holdRead() {
      await page.evaluate(() => {
        const viewer = window.artifactViewer;
        const request = viewer._api;
        const gate = new Promise(resolve => { window.__deliver = resolve; });
        window.__readHeld = false;
        viewer._api = async function (...args) {
          const data = await request.apply(this, args);
          window.__readHeld = true;
          await gate;
          return data;
        };
        window.__late = viewer._loadAnnotations();
        viewer._api = request; // only the read above is held
      });
      await page.waitForFunction(() => window.__readHeld);
      return { deliver: () => page.evaluate(() => { window.__deliver(); return window.__late; }) };
    },
    // Starts the viewer's timer through its own load handler. The real load may
    // come before the frame announces itself, which cancels the timer: a case
    // that needs it cannot depend on that order.
    armTimer: () => page.evaluate(() => {
      document.getElementById('artifact-viewer-frame').onload();
      window.__fired = 0;
    }),
    async fireTimer() {
      await t.armTimer();
      const result = await page.evaluate(() => {
        const viewer = window.artifactViewer;
        const render = viewer._renderPanel;
        let redraws = 0;
        viewer._renderPanel = function (...args) { redraws++; return render.apply(this, args); };
        window.__release();
        viewer._renderPanel = render;
        return { fired: window.__fired, redraws };
      });
      assert.equal(result.fired, 1, 'the timer fired');
      return result.redraws;
    },
    // The way a reader gets to the free-text field: its button in the artifact.
    async writeAnswer({ tap = false } = {}) {
      const button = frame.locator('[data-openpoet-question="NOTES"] [data-openpoet-answer]');
      await (tap ? button.tap() : button.click());
      await page.waitForFunction(() => document.activeElement?.tagName === 'TEXTAREA' && document.activeElement.closest('[data-question-id="NOTES"]'));
      await t.watchField('NOTES');
    },
    // From here on the same field has to stay in the page, and keep the focus.
    watchField: question => card(question).locator('textarea').evaluate(el => {
      window.__field = el;
      window.__blurs = 0;
      el.addEventListener('blur', () => window.__blurs++);
    }),
    async assertFieldKept() {
      assert.deepEqual(await page.evaluate(() => ({ inPage: window.__field.isConnected, focused: document.activeElement === window.__field, blurs: window.__blurs })),
        { inPage: true, focused: true, blurs: 0 }, 'the field being typed in stays, with the cursor');
    },
    // Someone else annotates the artifact: the viewer redraws when it loads the
    // note and again when the frame says where it placed it.
    async note() {
      const note = await t.api('POST', `/api/artifacts/${id}/annotations`, {
        version: 1, anchor: { type: 'element', selector: '#t', tag: 'h1', label: 'Decisions' }, body: 'note from someone else',
      });
      await page.waitForFunction(n => window.artifactViewer._annotations.some(a => a.id === n) && window.__placed.has(n), note.id);
    },
    pendingText: () => page.evaluate(() => window.artifactViewer._pending.get('NOTES')?.text),
    saved: async question => (await t.api('GET', `/api/artifacts/${id}/annotations?status=open`)).find(a => a.question_id === question) || null,
    async confirm() {
      await page.locator('#artifact-panel-confirm').click();
      await page.waitForFunction(() => window.artifactViewer._pending.size === 0 && !document.getElementById('artifact-panel-confirm').disabled);
    },
    async confirmAndExpect(text, question = 'NOTES') {
      await t.confirm();
      assert.equal((await t.saved(question))?.body, text, 'what was saved is all that was typed');
    },
    // The same answers, saved from another tab.
    async answerInOtherTab(answers) {
      const other = await ctx.newPage();
      try {
        await other.goto(baseURL, { waitUntil: 'domcontentloaded' });
        await api(other, 'PUT', `/api/artifacts/${id}/answers`, { version: 1, answers });
        await page.waitForFunction(all => all.every(given => window.artifactViewer._annotations.some(a =>
          a.question_id === given.question && a.body === (given.text || given.comment))), answers);
      } finally {
        await other.close();
      }
      await page.bringToFront();
    },
  };
  t.dispose = async () => {
    await api(page, 'PATCH', `/api/artifacts/${id}`, { status: 'archived' }).catch(() => {});
  };
  t.pageErrors = pageErrors;
  return t;
}

const PHONE = { viewport: { width: 390, height: 844 }, isMobile: true, hasTouch: true, deviceScaleFactor: 2 };

const CASES = {
  // --- the four situations the loss was measured in
  async timer(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    const redraws = await t.fireTimer();
    await t.page.keyboard.type(B);
    await t.assertFieldKept();
    await t.confirmAndExpect(A + B);
    assert.equal(redraws, 0, 'nothing changed, nothing was redrawn');
  },
  human: Object.assign(async t => {
    await t.open();
    await t.writeAnswer();
    await t.armTimer();
    await t.page.keyboard.type(A + B, { delay: 70 }); // about three seconds
    assert.ok(await t.page.evaluate(() => window.__fired) > 0, 'the timer fired while typing');
    await t.confirmAndExpect(A + B);
  }, { options: { hold: false } }),
  async note(t) {
    await t.open();
    await t.fireTimer();
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    await t.note();
    await t.page.keyboard.type(B);
    await t.assertFieldKept();
    await t.confirmAndExpect(A + B);
  },
  // A note of this reader is still being saved when they start an answer.
  async ownNote(t) {
    await t.open();
    const annotations = /\/annotations$/;
    let text = '';
    // Held: the request that saves the note, then the one that reads it back.
    for (const method of ['POST', 'GET']) {
      await t.page.locator('#artifact-viewer-annotate').click();
      await t.frame.locator('#t').click();
      await t.page.locator('#artifact-composer-text').fill('my own note');
      let pass;
      const gate = new Promise(resolve => { pass = resolve; });
      await t.page.route(annotations, async route => {
        if (route.request().method() === method) await gate;
        await route.continue();
      });
      await Promise.all([
        t.page.waitForRequest(request => annotations.test(request.url()) && request.method() === method),
        t.page.locator('#artifact-composer-save').click(),
      ]);
      if (method === 'GET') await t.page.waitForFunction(() => document.getElementById('artifact-panel-composer').classList.contains('hidden'));
      await t.page.locator('#artifact-panel-tab-answers').click();
      await t.field('NOTES').click();
      await t.watchField('NOTES');
      await t.page.keyboard.press('Control+End');
      await t.page.keyboard.type(A);
      pass();
      await t.page.waitForFunction(() => !document.getElementById('artifact-composer-save').disabled);
      await t.page.keyboard.type(B);
      await t.assertFieldKept();
      text += A + B;
      await t.confirmAndExpect(text);
      await t.page.unroute(annotations);
      await t.page.locator('#artifact-viewer-annotate').click(); // leaves annotate mode
    }
  },
  // Control: nothing redraws while typing. Passes with and without the fix.
  async control(t) {
    await t.open();
    await t.fireTimer();
    await t.writeAnswer();
    await t.page.keyboard.type(A + B);
    await t.confirmAndExpect(A + B);
  },

  // The notice the timer exists for still appears, and takes nothing away.
  async notice(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    await t.page.evaluate(() => { window.artifactViewer._bridgeReady = false; });
    assert.equal(await t.fireTimer(), 1);
    assert.match(await t.page.locator('#artifact-panel-hint').textContent(), /Annotations cannot be placed on this version/);
    await t.page.keyboard.type(B);
    await t.assertFieldKept();
    await t.confirmAndExpect(A + B);
  },

  // --- the comment of a choice
  async comment(t) {
    await t.open();
    await t.frame.locator('[data-openpoet-question="D1"] [data-openpoet-option="b"]').click();
    await t.page.locator('#artifact-viewer-pending-review').click();
    await t.field('D1').click();
    await t.watchField('D1');
    await t.page.keyboard.type(A);
    await t.note();
    // The choice changes in the artifact while its comment is being written.
    await t.page.evaluate(() => window.artifactViewer._onAnswerIntent({ question: 'D1', option: 'a' }));
    await t.page.keyboard.type(B);
    await t.assertFieldKept();
    assert.equal(await t.card('D1').locator('input[value="a"]').isChecked(), true);
    await t.confirmAndExpect(A + B, 'D1');
    assert.deepEqual((await t.saved('D1')).answer.options.map(o => o.id), ['a']);
  },

  async cursor(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type('Validate first');
    for (let i = 0; i < 'first'.length; i++) await t.page.keyboard.press('ArrowLeft');
    await t.note();
    await t.page.keyboard.type('in staging ');
    await t.assertFieldKept();
    await t.confirmAndExpect('Validate in staging first');
  },

  // --- answers saved in another tab
  async otherTabTyping(t) {
    // The same question, and another one: what is being typed stays, and the
    // rest of the panel follows what was saved.
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    await t.answerInOtherTab([{ question: 'NOTES', text: 'From the other tab' }, { question: 'D1', options: ['a'], comment: 'Short' }]);
    await t.page.keyboard.type(B);
    await t.assertFieldKept();
    assert.equal(await t.card('D1').locator('input[value="a"]').isChecked(), true, 'the other card shows the answer saved elsewhere');
    assert.equal(await t.field('D1').inputValue(), 'Short');
    assert.equal(await t.card('D1').locator('.artifact-question-state').textContent(), 'answered');
    await t.confirmAndExpect(A + B);
  },
  async otherTabIdle(t) {
    // The cursor is in the field but nothing was typed: the field follows the
    // answer saved elsewhere instead of offering the old one for editing.
    await t.open();
    await t.writeAnswer();
    await t.answerInOtherTab([{ question: 'NOTES', text: 'First' }]);
    assert.equal(await t.field('NOTES').inputValue(), 'First');
    await t.answerInOtherTab([{ question: 'NOTES', text: 'Second' }]);
    assert.equal(await t.field('NOTES').inputValue(), 'Second');
    await t.page.keyboard.press('Control+End');
    await t.page.keyboard.type(B);
    await t.assertFieldKept();
    await t.confirmAndExpect('Second' + B);
  },
  async otherTabSame(t) {
    // The other tab saves exactly what is typed here so far, and something else
    // right after. The typing goes on, also if the choice changes meanwhile.
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type(`${A} `);
    await t.answerInOtherTab([{ question: 'NOTES', text: A }]);
    await t.answerInOtherTab([{ question: 'NOTES', text: 'Different' }]);
    await t.page.keyboard.type('please');
    await t.assertFieldKept();
    await t.confirmAndExpect(`${A} please`);

    await t.card('D1').locator('input[value="a"]').check();
    await t.field('D1').fill('Local');
    await t.watchField('D1');
    await t.answerInOtherTab([{ question: 'D1', options: ['a'], comment: 'Local' }]);
    await t.answerInOtherTab([{ question: 'D1', options: ['a'], comment: 'Remote' }]);
    await t.page.evaluate(() => window.artifactViewer._onAnswerIntent({ question: 'D1', option: 'b' }));
    await t.assertFieldKept();
    await t.confirmAndExpect('Local', 'D1');
  },
  async otherTabLeft(t) {
    // The same text, and the user stops there: on leaving the field there is
    // nothing to confirm, and from then on it follows the saved answer.
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type(`${A} `);
    await t.answerInOtherTab([{ question: 'NOTES', text: A }]);
    await t.field('D1').focus();
    assert.equal(await t.field('NOTES').inputValue(), A);
    assert.equal(await t.card('NOTES').locator('.artifact-question-state').textContent(), 'answered');
    await t.answerInOtherTab([{ question: 'NOTES', text: 'Different' }]);
    assert.equal(await t.field('NOTES').inputValue(), 'Different');
  },

  // --- a new version is published while typing
  async newVersion(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    await t.api('PUT', `/api/artifacts/${t.id}`, { html: html('Decisions, revised'), base_version: 1 });
    await t.page.locator('#artifact-viewer-banner-open').waitFor({ state: 'visible' });
    await t.fireTimer();
    await t.page.keyboard.type(B);
    await t.assertFieldKept();
    // Moving to the new version rebuilds the panel. The text was typed for
    // version 1 and waits there.
    await t.page.locator('#artifact-viewer-banner-open').click();
    await t.reached(2);
    await t.writeAnswer();
    assert.equal(await t.field('NOTES').inputValue(), '', 'a text typed for version 1 is not offered as an answer to version 2');
    await t.page.locator('#artifact-viewer-version').selectOption('1');
    await t.reached(1);
    await t.page.locator('#artifact-viewer-pending-review').click();
    assert.equal(await t.field('NOTES').inputValue(), A + B);
    await t.confirmAndExpect(A + B);
  },

  // --- an accent being composed (dead key, phone keyboard)
  async accents(t) {
    await t.open();
    await t.writeAnswer();
    const cdp = await t.page.context().newCDPSession(t.page);
    const compose = text => cdp.send('Input.imeSetComposition', { text, selectionStart: text.length, selectionEnd: text.length });
    await t.page.keyboard.type('A decis');
    await compose('~');
    await t.note();
    await compose('ã');
    await t.fireTimer();
    await cdp.send('Input.insertText', { text: 'ã' });
    await t.page.keyboard.type('o é de vocês');
    await t.assertFieldKept();
    await t.confirmAndExpect('A decisão é de vocês');
  },

  // --- a phone: the field keeps the focus, so the keyboard stays open
  phone: Object.assign(async t => {
    await t.open();
    await t.writeAnswer({ tap: true });
    await t.page.keyboard.type(A);
    await t.note();
    await t.fireTimer();
    await t.page.keyboard.type(B);
    await t.assertFieldKept();
    await t.confirmAndExpect(A + B);
  }, { options: { context: PHONE } }),

  // --- typing goes on while the server saves or withdraws the answer
  async whileConfirming(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    await t.during('PUT', () => t.page.locator('#artifact-panel-confirm').click(), async () => {
      await t.field('NOTES').focus();
      await t.page.keyboard.press('Control+End');
      await t.page.keyboard.type(B);
    });
    assert.equal((await t.saved('NOTES')).body, A);
    assert.equal(await t.field('NOTES').inputValue(), A + B);
    assert.equal(await t.card('NOTES').locator('.artifact-question-state').textContent(), 'to confirm');
    await t.confirmAndExpect(A + B);
  },
  async whileWithdrawing(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    await t.confirm();
    await t.during('DELETE', () => t.card('NOTES').locator('[data-action="withdraw"]').click(), async () => {
      await t.field('NOTES').focus();
      await t.page.keyboard.press('Control+End');
      await t.page.keyboard.type(B);
      assert.equal(await t.page.locator('#artifact-panel-confirm').isDisabled(), true, 'one write at a time: this one could undo the next');
    });
    assert.equal(await t.saved('NOTES'), null);
    assert.equal(await t.field('NOTES').inputValue(), A + B);
    await t.confirmAndExpect(A + B);
  },
  // Another tab answers again right after the withdrawal, and that is shown before
  // this tab hears that the withdrawal is done: the new answer stays.
  async answeredAfterWithdrawing(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type('Old');
    await t.confirm();
    await t.page.route(/\/answers\/NOTES$/, async route => {
      const response = await route.fetch();
      await t.answerInOtherTab([{ question: 'NOTES', text: 'New' }]);
      await t.page.route(/\/annotations$/, read => read.abort()); // what is shown now is what counts
      await route.fulfill({ response });
    });
    await Promise.all([
      t.page.waitForResponse(/\/answers\/NOTES$/),
      t.card('NOTES').locator('[data-action="withdraw"]').click(),
    ]);
    await t.page.waitForFunction(() => !window.artifactViewer._writing);
    await t.page.waitForTimeout(200);
    assert.equal(await t.field('NOTES').inputValue(), 'New');
  },
  // What is typed meanwhile is the answer being replaced or withdrawn: equal to
  // the saved one until the request ends, and a change after it.
  async retypeWhileConfirming(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type('Yes');
    await t.confirm();
    await t.field('NOTES').fill('No');
    await t.during('PUT', () => t.page.locator('#artifact-panel-confirm').click(), () => t.field('NOTES').fill('Yes'));
    assert.equal((await t.saved('NOTES')).body, 'No');
    assert.equal(await t.field('NOTES').inputValue(), 'Yes');
    await t.confirmAndExpect('Yes');
  },
  async retypeWhileWithdrawing(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type('Yes');
    await t.confirm();
    await t.during('DELETE', () => t.card('NOTES').locator('[data-action="withdraw"]').click(), async () => {
      await t.field('NOTES').fill('');
      await t.field('NOTES').fill('Yes');
    });
    assert.equal(await t.saved('NOTES'), null);
    assert.equal(await t.field('NOTES').inputValue(), 'Yes');
    await t.confirmAndExpect('Yes');
  },
  // The same, and the annotations cannot be read after the write: the saved
  // answer the panel knows is still the old one, and nothing is compared with it.
  async retypeRefreshFails(t) {
    const annotations = /\/annotations$/;
    await t.open();
    await t.writeAnswer();
    for (const [method, saved] of [['PUT', 'No'], ['DELETE', null]]) {
      if (method === 'PUT') { // the DELETE starts from the "Yes" the PUT round saved
        await t.field('NOTES').fill('Yes');
        await t.confirm();
        await t.field('NOTES').fill('No');
      }
      const button = method === 'PUT' ? t.page.locator('#artifact-panel-confirm') : t.card('NOTES').locator('[data-action="withdraw"]');
      await t.during(method, () => button.click(), async () => {
        await t.field('NOTES').fill('');
        await t.field('NOTES').fill('Yes');
        await t.note(); // a read from before the write
        await t.page.route(annotations, route => route.abort());
      });
      await t.field('D1').fill(`Another answer, ${method}`);
      await t.page.unroute(annotations);
      await t.note(); // any later event reads the annotations again
      assert.equal((await t.saved('NOTES'))?.body ?? null, saved);
      assert.equal(await t.field('NOTES').inputValue(), 'Yes');
      await t.field('D1').fill('');
      await t.confirmAndExpect('Yes');
    }
  },
  // The server saves the answer, but what it says does not get here, and the user
  // leaves the field before the annotations are read again.
  async lostResponse(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type('Yes');
    await t.confirm();
    await t.field('NOTES').fill('No');
    await t.page.route(/\/answers$/, async route => {
      await route.fetch();
      await t.field('NOTES').fill('Yes');
      await route.fulfill({ status: 200, contentType: 'application/json', body: '[' });
    });
    let read;
    const gate = new Promise(resolve => { read = resolve; });
    await t.page.route(/\/annotations$/, async route => { await gate; await route.continue(); });
    await Promise.all([
      t.page.waitForResponse(/\/answers$/),
      t.page.locator('#artifact-panel-confirm').click(),
    ]);
    await t.field('D1').focus();
    read();
    await t.page.waitForFunction(() => window.artifactViewer._savedAnswer('NOTES')?.body === 'No');
    assert.equal(await t.field('NOTES').inputValue(), 'Yes');
    await t.page.unroute(/\/answers$/);
    await t.page.waitForFunction(() => !document.getElementById('artifact-panel-confirm').disabled);
    await t.confirmAndExpect('Yes');
  },
  // A read of the annotations from before a write, by this tab or another, is
  // delivered after it. What it says is out of date: it changes nothing.
  async lateRead(t) {
    await t.open();
    await t.writeAnswer();
    await t.api('PUT', `/api/artifacts/${t.id}/answers`, { version: 1, answers: [{ question: 'D1', options: ['a'] }] });
    await t.page.waitForFunction(() => window.artifactViewer._savedAnswer('D1'));
    await t.page.keyboard.type('Yes');
    await t.confirm();

    // This tab writes, and cannot read what the write left.
    const own = await t.holdRead();
    await t.field('NOTES').fill('No');
    await t.during('PUT', () => t.page.locator('#artifact-panel-confirm').click(), async () => {
      await t.field('NOTES').fill('Yes');
      await t.page.route(/\/annotations$/, route => route.abort());
    });
    await t.field('D1').focus(); // typing ended: the text is not protected by that
    await own.deliver();
    assert.equal(await t.pendingText(), 'Yes');
    // Withdrawing another answer meanwhile changes nothing for this one.
    await t.card('D1').locator('[data-action="withdraw"]').click();
    await t.page.waitForFunction(() => !window.artifactViewer._writing);
    await t.field('D1').fill('Comment');
    assert.equal(await t.pendingText(), 'Yes');
    await t.card('D1').locator('[data-action="discard"]').click();
    await t.page.unroute(/\/annotations$/);
    await t.note();
    assert.equal(await t.field('NOTES').inputValue(), 'Yes');
    await t.confirmAndExpect('Yes');
    assert.equal(await t.saved('D1'), null, 'the withdrawn answer was not sent again');

    // Another tab writes, and this one shows it before the old read arrives.
    const other = await t.holdRead();
    await t.answerInOtherTab([{ question: 'NOTES', text: 'No' }]);
    await t.field('NOTES').fill('Yes');
    await t.field('D1').focus();
    await other.deliver();
    assert.equal(await t.pendingText(), 'Yes');
    assert.equal(await t.page.evaluate(() => window.artifactViewer._savedAnswer('NOTES').body), 'No', 'the old read is not shown');
    await t.note();
    assert.equal(await t.field('NOTES').inputValue(), 'Yes');
    await t.confirmAndExpect('Yes');
  },
  // Confirming a text equal to the saved answer, by a button that takes no focus
  // (Safari), leaves no draft behind.
  async nothingToConfirm(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type('Yes');
    await t.confirm();
    await t.field('NOTES').fill('');
    await t.field('NOTES').fill('Yes');
    await t.page.locator('#artifact-panel-confirm').evaluate(el => el.click());
    assert.equal(await t.pendingText(), undefined);
    const key = await t.page.evaluate(() => window.artifactViewer._pendingKey());
    const stored = () => t.page.evaluate(k => sessionStorage.getItem(k), key);
    assert.equal(await stored(), null);
    // Nor does closing the viewer while still in the field.
    await t.field('NOTES').fill('');
    await t.field('NOTES').fill('Yes');
    await t.page.keyboard.press('Escape');
    assert.equal(await t.page.evaluate(() => window.artifactViewer.isOpen()), false);
    assert.equal(await stored(), null);
    // Nor does opening another artifact from there.
    await t.open();
    await t.page.waitForFunction(() => window.artifactViewer._savedAnswer('NOTES')?.body === 'Yes');
    await t.writeAnswer();
    await t.field('NOTES').fill('');
    await t.field('NOTES').fill('Yes');
    const other = await t.api('POST', '/api/artifacts', { title: 'E2E answer typing, other', html: html('Other') });
    await t.page.evaluate(i => { window.artifactViewer.open(i); }, other.id);
    await t.page.waitForFunction(i => window.artifactViewer._artifact?.id === i, other.id);
    assert.equal(await stored(), null);
    await t.api('PATCH', `/api/artifacts/${other.id}`, { status: 'archived' });
  },
  // The answer was saved, the panel could not read it back, and the typing goes
  // on: what was confirmed is still in the field.
  async refreshFails(t) {
    const annotations = /\/annotations$/;
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    let broken = 0;
    await t.page.route(annotations, route => {
      broken++;
      return route.fulfill({ status: 200, contentType: 'application/json', body: '[' });
    });
    await Promise.all([
      t.page.waitForResponse(response => annotations.test(response.url())),
      t.during('PUT', () => t.page.locator('#artifact-panel-confirm').click(), async () => {}),
    ]);
    assert.ok(broken > 0, 'the panel tried to read the answer back');
    await t.field('NOTES').focus();
    await t.page.keyboard.press('Control+End');
    await t.page.keyboard.type(B);
    await t.page.unroute(annotations);
    await t.confirmAndExpect(A + B);
  },
  // An answer to version 1 is still being saved when the reader moves to version
  // 2: the draft waiting there is not erased before the panel gets to read it.
  async otherVersionDraft(t) {
    await t.open();
    await t.api('PUT', `/api/artifacts/${t.id}`, { html: html('Decisions, revised'), base_version: 1 });
    await t.page.locator('#artifact-viewer-banner-open').click();
    await t.reached(2);
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    await t.page.locator('#artifact-viewer-version').selectOption('1');
    await t.reached(1);
    await t.writeAnswer();
    await t.page.keyboard.type('For version 1');
    let loadQuestions;
    const gate = new Promise(resolve => { loadQuestions = resolve; });
    await t.page.route(/\/questions\?v=2$/, async route => { await gate; await route.continue(); });
    await t.during('PUT', () => t.page.locator('#artifact-panel-confirm').click(), () => Promise.all([
      t.page.waitForRequest(/\/questions\?v=2$/),
      t.page.locator('#artifact-viewer-version').selectOption('2'),
    ]));
    assert.deepEqual(await t.page.evaluate(() => [window.artifactViewer._version, window.artifactViewer._questions.length]), [2, 0]);
    assert.equal((await t.saved('NOTES')).body, 'For version 1');
    loadQuestions();
    await t.reached(2);
    await t.page.locator('#artifact-viewer-pending-review').click();
    assert.equal(await t.field('NOTES').inputValue(), A);
    // What was confirmed for version 1 is not a draft there any more: it would
    // replace the newer answer.
    await t.confirmAndExpect(A);
    await t.page.locator('#artifact-viewer-version').selectOption('1');
    await t.reached(1);
    assert.equal(await t.pendingText(), undefined);
    await t.writeAnswer();
    assert.equal(await t.field('NOTES').inputValue(), A);
  },

  // The same, and the reader is back on version 1 when the answer is saved, before
  // its questions were read again.
  async thereAndBackWhileSending(t) {
    const select = version => t.page.locator('#artifact-viewer-version').selectOption(version);
    await t.open();
    await t.api('PUT', `/api/artifacts/${t.id}`, { html: html('Decisions, revised'), base_version: 1 });
    await t.page.locator('#artifact-viewer-banner-open').waitFor({ state: 'visible' });
    await t.writeAnswer();
    await t.page.keyboard.type('For version 1');
    let loadQuestions;
    const gate = new Promise(resolve => { loadQuestions = resolve; });
    const questions = /\/questions\?v=1$/;
    await t.page.route(questions, async route => { await gate; await route.continue(); });
    await t.during('PUT', () => t.page.locator('#artifact-panel-confirm').click(), async () => {
      await select('2');
      await t.reached(2);
      await Promise.all([t.page.waitForRequest(questions), select('1')]);
    });
    assert.deepEqual(await t.page.evaluate(() => [window.artifactViewer._version, window.artifactViewer._questions.length]), [1, 0]);
    await select('2');
    await t.reached(2);
    loadQuestions();
    await t.writeAnswer();
    await t.field('NOTES').fill(A);
    await t.confirmAndExpect(A);
    await select('1');
    await t.reached(1);
    assert.equal(await t.pendingText(), undefined, 'the answer confirmed first does not come back as a draft');
    await t.writeAnswer();
    assert.equal(await t.field('NOTES').inputValue(), A);
  },
  // The reader closes the viewer while the answer is being saved, with more typed
  // since, and opens it again. A read from before all that arrives first.
  async closeWhileSending(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type('Yes');
    await t.confirm();
    const old = await t.holdRead();
    await t.field('NOTES').fill('No');
    await t.during('PUT', () => t.page.locator('#artifact-panel-confirm').click(), async () => {
      await t.field('NOTES').fill('Yes');
      await t.page.keyboard.press('Escape');
      assert.equal(await t.page.evaluate(() => window.artifactViewer.isOpen()), false);
    });
    assert.equal((await t.saved('NOTES')).body, 'No');
    let read;
    const gate = new Promise(resolve => { read = resolve; });
    const annotations = /\/annotations$/;
    await t.page.route(annotations, async route => { await gate; await route.continue(); });
    await t.open();
    await old.deliver();
    assert.equal(await t.page.evaluate(() => window.artifactViewer._annotations.length), 0, 'the old read is not shown');
    read();
    await t.page.waitForFunction(() => window.artifactViewer._savedAnswer('NOTES')?.body === 'No');
    await t.writeAnswer();
    assert.equal(await t.field('NOTES').inputValue(), 'Yes');
    await t.confirmAndExpect('Yes');
  },
  // The reader went to version 2 and back before the questions of version 1 were
  // read, and that first request fails while they type.
  async lateQuestions(t) {
    await t.open();
    await t.api('PUT', `/api/artifacts/${t.id}`, { html: html('Decisions, revised'), base_version: 1 });
    await t.page.locator('#artifact-viewer-banner-open').click();
    await t.reached(2);
    let fail;
    const gate = new Promise(resolve => { fail = resolve; });
    const questions = /\/questions\?v=1$/;
    await t.page.route(questions, async route => { await gate; await route.abort(); }, { times: 1 });
    const select = version => t.page.locator('#artifact-viewer-version').selectOption(version);
    await t.page.evaluate(() => {
      const viewer = window.artifactViewer;
      viewer._loadQuestions = function () {
        delete viewer._loadQuestions; // only the first one is kept track of
        window.__lateQuestions = viewer._loadQuestions();
      };
    });
    await Promise.all([t.page.waitForRequest(questions), select('1')]);
    await select('2');
    await t.reached(2);
    await select('1');
    await t.reached(1);
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    fail();
    await t.page.evaluate(() => window.__lateQuestions);
    await t.page.keyboard.type(B);
    await t.assertFieldKept();
    await t.confirmAndExpect(A + B);
  },

  // A discard pressed without the field losing the focus (Safari gives buttons
  // none) brings the saved answer back: a kept field is not a stale one.
  async discard(t) {
    await t.open();
    await t.writeAnswer();
    await t.page.keyboard.type(A);
    await t.confirm();
    await t.field('NOTES').focus();
    await t.watchField('NOTES');
    await t.page.keyboard.press('Control+End');
    await t.page.keyboard.type(B);
    await t.card('NOTES').locator('[data-action="discard"]').evaluate(el => el.click());
    await t.assertFieldKept();
    assert.equal(await t.field('NOTES').inputValue(), A);
    assert.equal(await t.card('NOTES').locator('.artifact-question-state').textContent(), 'answered');
    // The choice was changed and the comment only got a line break.
    await t.card('D1').locator('input[value="a"]').check();
    await t.field('D1').fill('Short');
    await t.confirm();
    await t.card('D1').locator('input[value="b"]').check();
    await t.field('D1').fill('Short\n');
    await t.card('D1').locator('[data-action="discard"]').click();
    assert.equal(await t.card('D1').locator('input[value="a"]').isChecked(), true);
    assert.equal(await t.field('D1').inputValue(), 'Short');
  },
};

async function runCase(browser, run) {
  const t = await openCase(browser, run.options);
  try {
    await run(t);
    assert.deepEqual(t.pageErrors, [], `page errors: ${t.pageErrors.join(' | ')}`);
  } finally {
    await t.dispose();
  }
}

// Whatever a case waits for, the next ones still run.
async function within(ms, promise) {
  let timer;
  const limit = new Promise((_, reject) => { timer = setTimeout(() => reject(new Error(`the case took more than ${ms} ms`)), ms); });
  try {
    return await Promise.race([promise, limit]);
  } finally {
    clearTimeout(timer);
  }
}

async function main() {
  assert.ok(Number.isInteger(REPS) && REPS > 0, 'OPENPOET_E2E_REPS must be a positive whole number');
  const unknown = ONLY.filter(name => !Object.hasOwn(CASES, name));
  assert.deepEqual(unknown, [], `unknown cases: ${unknown.join(', ')}`);
  const browser = await chromium.launch({ headless: true });
  let failed = 0;
  try {
    for (const [name, run] of Object.entries(CASES)) {
      if (ONLY.length > 0 && !ONLY.includes(name)) continue;
      let passed = 0;
      let firstError = null;
      for (let i = 0; i < REPS; i++) {
        try {
          await within(CASE_LIMIT, runCase(browser, run));
          passed++;
        } catch (err) {
          firstError = firstError || err;
        } finally {
          await Promise.all(browser.contexts().map(ctx => ctx.close()));
        }
      }
      console.log(`${passed === REPS ? 'ok  ' : 'FAIL'} ${name} ${passed}/${REPS}`);
      if (firstError) {
        failed++;
        console.log(String(firstError.message).split('\n').slice(0, 12).map(line => `     ${line}`).join('\n'));
      }
    }
  } finally {
    await browser.close();
  }
  if (failed > 0) throw new Error(`${failed} case(s) failed`);
  console.log('artifact answer typing smoke: OK');
}

main().catch(err => {
  console.error(err.message);
  process.exit(1);
});
