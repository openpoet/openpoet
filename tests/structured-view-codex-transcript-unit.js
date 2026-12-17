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

console.log('PASS structured-view-codex-transcript-unit');
