#!/usr/bin/env node

// Regression: a Codex/Antigravity transcript "tokens" row (token usage) must
// not become an assistant message in the structured view, and the message
// badge must name the session's backend (antigravity sessions were labelled
// "codex"). The rows below mirror a real Antigravity ACP turn.

const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const context = { clearInterval, clearTimeout, console, setInterval, setTimeout, innerWidth: 1366, document: { getElementById: () => null } };
context.window = context;
context.globalThis = context;

const source = fs.readFileSync('web/static/js/structured-view.js', 'utf8');
vm.runInNewContext(`${source}\nwindow.StructuredViewManagerForTest = StructuredViewManager;`, context);
const sv = new context.StructuredViewManagerForTest();

const backends = { 'agy-session': 'antigravity', 'codex-session': 'codex' };
context.terminalManager = {
  isAntigravityACPSession: id => backends[id] === 'antigravity',
};

const rows = [
  { id: 2, kind: 'user', text: 'oi' },
  { id: 3, kind: 'assistant', text: 'Oi! Como' },
  { id: 3, kind: 'assistant', text: ' posso ajudar hoje?', append: true },
  { id: 4, kind: 'tokens', title: 'Token usage', text: 'Input 12258, output 130', status: 'complete' },
];

function render(sessionId) {
  const view = { sessionId, codexTranscript: { order: [], items: new Map() } };
  for (const row of rows) sv._upsertCodexTranscriptItem(view, row);
  return view.codexTranscript.order
    .map(id => sv._codexTranscriptItemToEvent(view.codexTranscript.items.get(id), view))
    .filter(Boolean);
}

for (const [sessionId, backend] of Object.entries(backends)) {
  const events = render(sessionId);
  const assistants = events.filter(e => e.type === 'assistant');
  assert.equal(events.length, 2, `${backend}: expected user + assistant, got ${JSON.stringify(events)}`);
  assert.equal(assistants.length, 1, `${backend}: token usage must not be an assistant message`);
  assert.equal(assistants[0].message.content_blocks[0].text, 'Oi! Como posso ajudar hoje?');
  assert.ok(
    !JSON.stringify(events).includes('Token usage') && !JSON.stringify(events).includes('12258'),
    `${backend}: token usage leaked into the messages`,
  );
  assert.equal(assistants[0].message.model, backend, `${backend}: badge must name the backend`);
}

// Tool cards carry the same badge.
const agyView = { sessionId: 'agy-session' };
const cmd = sv._codexTranscriptItemToEvent({ id: 9, kind: 'command', command: 'ls', text: 'a' }, agyView);
assert.equal(cmd.message.model, 'antigravity');

// A CLI notice is not something the agent said: no assistant role, no badge.
for (const kind of ['warning', 'error', 'status']) {
  const notice = sv._codexTranscriptItemToEvent({ id: 10, kind, title: 'Codex warning', text: 'Model metadata not found' }, agyView);
  assert.equal(notice.type, 'notice', `${kind} must not be an assistant message`);
  assert.equal(notice.level, kind);
  assert.equal(notice.title, 'Codex warning');
  assert.equal(notice.text, 'Model metadata not found');
  assert.equal(notice.message, undefined);
}

// Usage lives in the token bar. On a reload the runner state arrives before
// the transcript snapshot; loading the snapshot must not zero the bar.
const tokenCells = {};
const fakeEl = () => ({ innerHTML: '', textContent: '', appendChild() {}, querySelector: () => null, querySelectorAll: () => [], classList: { add() {}, remove() {}, toggle() {}, contains: () => false }, hidden: true });
const barView = {
  sessionId: 'agy-session',
  codexState: { lastInputTokens: 12258, lastOutputTokens: 130 },
  codexTranscript: { order: [], items: new Map() },
  totalTokens: { input: 12258, output: 130, cache_read: 0, cache_create: 0 },
  events: [], uuidTypeMap: new Map(), toolIdMap: new Map(), messageIdMap: new Map(), tokenAccountedIds: new Set(),
  messagesEl: fakeEl(), modePillEl: null, modelInfoEl: null,
  tokenBarEl: { querySelector: sel => (tokenCells[sel] = tokenCells[sel] || { textContent: '' }) },
};
sv.views.set('agy-session', barView);
sv._scrollToBottom = () => {};
sv._appendEventToDOM = () => {};
sv.loadCodexTranscriptSnapshot('agy-session', { events: rows });
assert.equal(barView.totalTokens.input, 12258, 'snapshot load zeroed the input tokens');
assert.equal(barView.totalTokens.output, 130, 'snapshot load zeroed the output tokens');
assert.equal(tokenCells['[data-token="input"]'].textContent, sv._formatNum(12258));

console.log('PASS structured-view-codex-transcript-unit');
