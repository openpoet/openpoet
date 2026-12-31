#!/usr/bin/env node

// The real page and scripts, served from web/ without a server: text that comes
// from messages, documents, tools, file names and cards is shown as text or as
// clean markup, and ordinary markdown renders exactly as marked produces it.

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const { chromium } = require('playwright');

const ORIGIN = 'http://openpoet.test';
const TYPES = { '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.png': 'image/png' };

const MARK = id => `<img src=x onerror="window.__ran.push('${id}')">`;

const MARKUP = id => [
  MARK(`${id}:img`),
  `<svg onload="window.__ran.push('${id}:svg')"></svg>`,
  `<details open ontoggle="window.__ran.push('${id}:details')">x</details>`,
  `<iframe srcdoc="<script>parent.__ran.push('${id}:srcdoc')</script>"></iframe>`,
  `<style>body{--from-message:1}</style>`,
  `<form action="/api/x"><button>go</button></form>`,
  `[plain](javascript:window.__ran.push('${id}:link'))`,
  `<a href="java&#9;script:window.__ran.push('${id}:tab')">tab</a>`,
  `<a href="data:text/html,<script>1</script>">data</a>`,
  `<svg><a xlink:href="javascript:window.__ran.push('${id}:xlink')"><text y="9">x</text></a></svg>`,
].join('\n\n');

const ORDINARY = `# Title

Some **bold**, *italic*, ~~gone~~ and \`inline <code>\` text.

- one
  - nested
- [x] done
- [ ] open

1. first
2. second

| Left | Right |
|:-----|------:|
| a    | 1     |

\`\`\`js
const a = 1 < 2 && "x";
\`\`\`

> quote

[web](https://example.com/a?b=1&c=2 "tip") [app](/app/artifact/ab12) [anchor](#title) [mail](mailto:dev@example.com)

![pixel](data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==) ![remote](https://example.com/i.png)

<details><summary>More</summary>inside</details>

<a href="#" data-action="open-doc" data-doc-id="d1" style="color:var(--color-primary)">Open</a> <kbd>Esc</kbd> <br>

---
`;

async function newPage(browser) {
  const page = await browser.newPage({ viewport: { width: 1366, height: 900 } });
  await page.addInitScript(() => { window.__ran = []; });
  await page.route('**/*', route => {
    const url = new URL(route.request().url());
    if (url.origin !== ORIGIN) return route.abort();
    if (url.pathname === '/') {
      return route.fulfill({ contentType: 'text/html', body: fs.readFileSync('web/templates/index.html', 'utf8') });
    }
    if (url.pathname.startsWith('/static/')) {
      const file = path.join('web', url.pathname);
      if (fs.existsSync(file)) {
        return route.fulfill({ contentType: TYPES[path.extname(file)] || 'text/plain', body: fs.readFileSync(file) });
      }
    }
    return route.fulfill({ status: 404, contentType: 'application/json', body: '{}' });
  });
  await page.goto(`${ORIGIN}/`, { waitUntil: 'load' });
  await page.waitForFunction(() => window.app && window.aiChat && window.structuredView && window.fileViewer);
  return page;
}

// Each check gets { id, markup, mark } and may return an element to inspect.
const RENDERERS = {
  'message text': ({ markup }) => window.structuredView._renderTextBlock({ type: 'text', text: markup }),
  'tool result': ({ markup }) =>
    window.structuredView._renderToolResultBlock({ content: JSON.stringify([{ type: 'text', text: markup }]) }),
  'chat message': ({ markup }) => window.aiChat.addMessage('assistant', markup),
  'document': ({ markup }) => {
    window.docViewer.openWithContent('Doc', markup, { updateURL: false });
    return window.docViewer.contentEl;
  },
  'markdown file': ({ markup }) => {
    window.fileViewer.renderMarkdown(markup, '/api/files');
    return window.fileViewer.markdownEl;
  },
  'memory doc': async ({ markup }) => {
    const el = document.getElementById('memory-doc-content') || document.createElement('div');
    el.id = 'memory-doc-content';
    document.body.appendChild(el);
    window.app.api = async () => ({ exists: true, content: markup, version: 1 });
    await window.app.loadMemoryDoc(1);
    return el;
  },
};

const FIELDS = {
  'toast': ({ mark }) => window.app.showToast('Error', mark, 'error'),
  'project card': ({ mark, app, host }) => {
    host.innerHTML = app._renderProjectCard({
      id: 1, name: 'p', path: '/home/dev', type: 'local',
      tags: [{ id: 1, name: 't', color: `red">${mark}` }],
    });
  },
  'project form': ({ mark, app }) => app.showProjectModal({
    id: 1, name: `n">${mark}`, path: `p">${mark}`, type: 'remote', tool_policy: `t">${mark}`,
    ssh_host: { String: `h">${mark}` }, ssh_user: { String: `u">${mark}` },
  }),
  'MCP form': ({ mark, app }) => app.showMCPModal({
    id: 1, name: `n">${mark}`, command: `c">${mark}`, args: `a">${mark}`, env: `e">${mark}`,
  }),
  'usage': ({ mark, app, host }) => {
    host.innerHTML = app.renderACPUsageStat({
      acp_usage: { current_model: mark, model_multiplier: mark, premium_requests: 1 },
    });
  },
  'agent picker': ({ mark }) => {
    window.aiChat.agents = [{ id: 1, name: `</select>${mark}` }, { id: 2, name: 'b' }];
    window.aiChat.messagesContainer.replaceChildren();
    window.aiChat.addWelcomeMessage();
  },
  'suggestion': ({ mark, app }) => app.showAISuggestion({
    suggestion_id: 1, conversation_id: 1, proactive_type: mark, title: mark,
    actions: [{ action: `x">${mark}`, style: `y">${mark}`, label: mark }],
  }),
  'project tools': async ({ mark, app }) => {
    const el = document.createElement('div');
    el.id = 'project-tools-list';
    document.body.appendChild(el);
    app.api = async () => [{ name: `n">${mark}`, description: mark, enabled: true }];
    await app.loadProjectTools(1);
  },
  'stop confirmation': async ({ mark, app }) => {
    app.api = async () => ({ id: 1, project_id: 1, status: 'in_progress', title: mark });
    await app.stopSession('s1');
  },
};

async function main() {
  const browser = await chromium.launch({ headless: true });
  const failures = [];
  const check = (name, fn) => {
    try { fn(); console.log(`  ok   ${name}`); } catch (e) {
      failures.push(name);
      console.log(`  FAIL ${name}: ${String(e.message).split('\n').slice(0, 6).join(' ').slice(0, 300)}`);
    }
  };

  try {
    const groups = [];

    groups.push((async () => {
      const page = await newPage(browser);
      for (const [name, render] of Object.entries(RENDERERS)) {
        const out = await page.evaluate(async ({ source, id, markup }) => {
          window.__ran.length = 0;
          const el = await eval(`(${source})`)({ id, markup });
          if (el && !el.isConnected) document.body.appendChild(el);
          await new Promise(resolve => setTimeout(resolve, 150));
          const links = [...el.querySelectorAll('a')].map(a => a.getAttribute('href') || a.getAttribute('xlink:href') || '');
          return {
            ran: [...window.__ran],
            links: links.filter(h => /^[\s\x00-\x1f]*(java\s*script|data|vbscript):/i.test(h)),
            handlers: [...el.querySelectorAll('*')].flatMap(n => n.getAttributeNames().filter(a => a.startsWith('on') && !n.closest('.modal-container'))),
            tags: [...el.querySelectorAll('script, iframe, style, form, object, embed')].map(n => n.tagName),
          };
        }, { source: render.toString(), id: name, markup: MARKUP(name) });
        check(`${name}: markup is inert`, () => assert.deepEqual(out, { ran: [], links: [], handlers: [], tags: [] }));
      }

      const ordinary = await page.evaluate(async ({ sources, text }) => {
        FileViewer._initMarked();
        const normal = html => { const t = document.createElement('template'); t.innerHTML = html; return t.innerHTML; };
        const expected = normal(marked.parse(text));
        const out = {};
        for (const [name, source] of Object.entries(sources)) {
          const el = await eval(`(${source})`)({ id: name, markup: text });
          const body = el.querySelector('.sv-result-text, .ai-chat-msg-content, .meta-rendered') || el;
          out[name] = normal(body.innerHTML) === expected ? 'same' : body.innerHTML;
        }
        return out;
      }, { sources: Object.fromEntries(Object.entries(RENDERERS).map(([k, v]) => [k, v.toString()])), text: ORDINARY });
      for (const [name, result] of Object.entries(ordinary)) {
        check(`${name}: ordinary markdown is unchanged`, () => assert.equal(result, 'same'));
      }

      const target = await page.evaluate(() => {
        const el = window.structuredView._renderTextBlock({ text: '<a target="_blank" href="https://example.com">x</a>' });
        return el.querySelector('a').target;
      });
      check('a link may still open a new tab', () => assert.equal(target, '_blank'));

      const diagram = await page.evaluate(async () => {
        window.fileViewer.renderMarkdown('```mermaid\nflowchart LR\n  A["a < b & c"] -->|yes| B["x<br/>y"]\n```');
        const el = window.fileViewer.markdownEl;
        for (let i = 0; i < 50 && !el.querySelector('.mermaid svg .node'); i++) await new Promise(r => setTimeout(r, 100));
        return { nodes: el.querySelectorAll('.mermaid svg .node').length, text: el.textContent };
      });
      check('diagrams still render', () => {
        assert.equal(diagram.nodes, 2);
        assert.match(diagram.text, /a < b & c/);
      });
      await page.close();
    })());

    groups.push((async () => {
      const page = await newPage(browser);
      for (const [name, render] of Object.entries(FIELDS)) {
        const found = await page.evaluate(async ({ source, mark }) => {
          const original = window.app.api;
          const host = document.body.appendChild(document.createElement('div'));
          const app = window.app;
          try { await eval(`(${source})`)({ mark, app, host }); } finally { app.api = original; }
          // Counted in the page, not by waiting for an image to fail.
          const elements = [...document.querySelectorAll('[onerror]')];
          elements.forEach(el => el.remove());
          return elements.length;
        }, { source: render.toString(), mark: MARK(name) });
        check(`${name}: field is shown as text`, () => assert.equal(found, 0));
      }

      const clicks = await page.evaluate(async () => {
        window.__ran.length = 0;
        const names = [`a');window.__ran.push('quote');('`, `b&#39;);window.__ran.push('entity');(&#39;`, `c\\');window.__ran.push('slash');//`, `d"onmouseover="window.__ran.push('attr')`];
        const seen = [];
        fileBrowser.fileList = document.body.appendChild(document.createElement('div'));
        fileBrowser.currentPath = '';
        fileBrowser.loadFiles = p => seen.push(p);
        fileBrowser.openFile = p => seen.push(p);
        fileBrowser.renderFiles([
          ...names.map(n => ({ name: n, path: n, is_dir: true })),
          ...names.map(n => ({ name: n, path: n, is_dir: false, size: 1 })),
        ]);
        const errors = [];
        window.addEventListener('error', e => errors.push(e.message));
        fileBrowser.fileList.querySelectorAll('.file-item').forEach(el => {
          el.dispatchEvent(new MouseEvent('mouseover'));
          el.click();
        });

        const attr = names.map(n => {
          const el = document.createElement('div');
          el.innerHTML = `<b onclick="window.__got = '${app._escapeAttr(n)}'"></b>`;
          el.firstChild.click();
          return window.__got;
        });
        return { ran: [...window.__ran], seen, errors, attr, names };
      });
      check('file names reach the click handler as they are', () => {
        assert.deepEqual(clicks.ran, []);
        assert.deepEqual(clicks.errors, []);
        assert.deepEqual(clicks.seen, [...clicks.names, ...clicks.names]);
        assert.deepEqual(clicks.attr, clicks.names);
      });

      const opened = await page.evaluate(() => {
        const urls = [];
        const open = window.open;
        window.open = u => { urls.push(u); };
        for (const link of ['javascript:1', 'data:text/html,x', 'https://example.com/doc', '/docs/a']) {
          DecisionQueue.prototype.openDocument.call({ card: { link } });
        }
        window.open = open;
        return urls;
      });
      check('a card opens web links only', () => assert.deepEqual(opened, ['https://example.com/doc', 'http://openpoet.test/docs/a']));
      await page.close();
    })());

    await Promise.all(groups);
  } finally {
    await browser.close();
  }
  if (failures.length > 0) {
    console.error(`render-markup-smoke: ${failures.length} failing`);
    process.exit(1);
  }
  console.log('render-markup-smoke: ok');
}

main().catch(err => {
  console.error(err);
  process.exit(1);
});
