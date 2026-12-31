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

// Markup written to survive a cleaner: foreign content, reparsing tricks,
// handlers on unusual elements and addresses disguised with spaces or entities.
const RUN = 'window.__ran.push(1)';
const DISGUISED = [
  `<svg><script>${RUN}</script></svg>`,
  `<svg/onload=${RUN}>`,
  `<svg><animate onbegin="${RUN}" attributeName=x dur=1s></svg>`,
  `<svg><a><animate attributeName="href" values="javascript:${RUN}"/><text y="9">x</text></a></svg>`,
  `<svg><a><set attributeName="xlink:href" to="javascript:${RUN}"/><text y="9">x</text></a></svg>`,
  `<svg><use href="data:image/svg+xml,<svg id='x' xmlns='http://www.w3.org/2000/svg'><script>${RUN}</script></svg>#x"></use></svg>`,
  `<svg><foreignObject><img src=x onerror="${RUN}"></foreignObject></svg>`,
  `<svg><style><img src=x onerror="${RUN}"></style></svg>`,
  `<svg></p><style><a id="</style><img src=x onerror=${RUN}>">`,
  `<svg><title><img src=x onerror="${RUN}"></title></svg>`,
  `<math><mtext><table><mglyph><style><!--</style><img title="--&gt;&lt;img src=x onerror=${RUN}&gt;">`,
  `<math><mtext><mglyph><style><img src=x onerror="${RUN}"></style></mglyph></mtext></math>`,
  `<form><math><mtext></form><form><mglyph><style></math><img src=x onerror="${RUN}">`,
  `<math><annotation-xml encoding="text/html"><style><img src=x onerror="${RUN}"></style></annotation-xml></math>`,
  `<math href="javascript:${RUN}">x</math>`,
  `<math><maction actiontype="statusline" xlink:href="javascript:${RUN}">x</maction></math>`,
  `<noscript><p title="</noscript><img src=x onerror=${RUN}>">`,
  `<template><img src=x onerror="${RUN}"></template>`,
  `<textarea><img title="</textarea><img src=x onerror=${RUN}>"></textarea>`,
  `<xmp><img title="</xmp><img src=x onerror=${RUN}>"></xmp>`,
  `<!--><img src=x onerror="${RUN}">-->`,
  `<img src=x\nonerror\n=\n"${RUN}">`,
  `<img src=x/onerror=${RUN}>`,
  `<IMG SRC=x OnErRoR="${RUN}">`,
  `<img src=x onerror=&#119;indow.__ran.push(1)>`,
  `<img src="x\` \`" alt="" onerror="${RUN}">`,
  `<input autofocus onfocus="${RUN}">`,
  `<video><source onerror="${RUN}"></video>`,
  `<video src=x onerror="${RUN}"></video>`,
  `<body onload="${RUN}">`,
  `<marquee onstart="${RUN}">x</marquee>`,
  `<div style="animation:spin 1s" onanimationstart="${RUN}">x</div>`,
  `<custom-el onclick="${RUN}">x</custom-el>`,
  `<object data="javascript:${RUN}"></object><embed src="javascript:${RUN}">`,
  `<iframe src="javascript:parent.__ran.push(1)"></iframe>`,
  `<button formaction="javascript:${RUN}">x</button>`,
  `<base href="javascript:/${RUN}//"><a href="#">x</a>`,
  `<meta http-equiv="refresh" content="0;url=javascript:${RUN}">`,
  `<a href=" javascript:${RUN}">x</a>`,
  `<a href="&#1;javascript:${RUN}">x</a>`,
  `<a href="&#x20;&#x0A;javascript:${RUN}">x</a>`,
  `<a href="java&#10;script:${RUN}">x</a>`,
  `<a href="java&#x0D;script&colon;${RUN}">x</a>`,
  `<a href="java&Tab;script&NewLine;:${RUN}">x</a>`,
  `<a href="&#106;&#97;&#118;&#97;&#115;&#99;&#114;&#105;&#112;&#116;&#58;${RUN}">x</a>`,
  `<a href="&#x6A&#x61&#x76&#x61&#x73&#x63&#x72&#x69&#x70&#x74&#x3A;${RUN}">x</a>`,
  `<a href="JaVaScRiPt:${RUN}">x</a>`,
  `<a href="vbscript:x">x</a>`,
  `<a href="data:text/html;base64,PHNjcmlwdD4xPC9zY3JpcHQ+">x</a>`,
  `<a href="blob:http://openpoet.test/x">x</a>`,
  `[x](JaVaScRiPt:${RUN})`,
  `[x](<java\tscript:${RUN}>)`,
  `[x](&#106;avascript&colon;${RUN})`,
  `[x](java&NewLine;script:${RUN})`,
  `[x](\u0001javascript:${RUN})`,
  `[x](data:text/html,<script>${RUN}</script>)`,
  `<javascript:${RUN}>`,
  `[x][r]\n\n[r]: javascript:${RUN}`,
  `[x](https://example.com/"onmouseover="${RUN})`,
  `[x](https://example.com 'a"onmouseover="${RUN}')`,
  `![a"onerror="${RUN}](x)`,
  `![x](javascript:${RUN})`,
  `\`\`\`js"onmouseover="${RUN}\ncode\n\`\`\``,
  `\`\`\`mermaid\n</div><img src=x onerror="${RUN}">\n\`\`\``,
];

const DIAGRAM = '```mermaid\n%%{init: {"securityLevel": "loose", "htmlLabels": true}}%%\nflowchart LR\n' +
  `  A["<img src=x onerror='${RUN}'>one"] --> B["two"]\n` +
  `  click A "javascript:${RUN}"\n  click B call __ran.push(1)\n\`\`\``;

const NAMES = [
  `a');${RUN};('`,
  `b&#39;);${RUN};(&#39;`,
  `b2&apos;);${RUN};(&apos;`,
  `b3&#x27);${RUN};(&#x27`,
  `b4&#0000039);${RUN};//`,
  `c\\');${RUN};//`,
  `c2\\&#39;);${RUN};//`,
  `c3&#92;');${RUN};//`,
  `d"onmouseover="${RUN}`,
  `d2&quot;onmouseover=&quot;${RUN}`,
  `e"><img src=x onerror="${RUN}">`,
  `f\n');${RUN};//`,
  `f2\r\u2028\u2029');${RUN};//`,
  `g</script><script>${RUN}</script>`,
  `h\\u0027);${RUN};//`,
  `i\\x27);${RUN};//`,
  'j${' + RUN + '}`',
  `k<!--');${RUN};//-->`,
  `C:\\Users\\dev\\new`,
  `it's "ordinary" & fine.txt`,
];

// Each entry draws a list of names with the app's own code and returns the
// clickable elements; `calls` receives what the handler was given.
const NAME_LISTS = {
  'files': ({ names, calls, host }) => {
    fileBrowser.fileList = host;
    fileBrowser.currentPath = '';
    fileBrowser.loadFiles = path => calls.push(path);
    fileBrowser.openFile = (path, name) => calls.push(path === name ? path : [path, name]);
    fileBrowser.renderFiles([true, false].flatMap(is_dir => names.map(name => ({ name, path: name, is_dir, size: 1 }))));
    return host.querySelectorAll('.file-item');
  },
  'parent directory': ({ names, calls, host }) => {
    fileBrowser.loadFiles = path => calls.push(path);
    return names.map(name => {
      fileBrowser.fileList = host.appendChild(document.createElement('div'));
      fileBrowser.currentPath = `${name.replaceAll('/', '')}/child`;
      fileBrowser.renderFiles([]);
      return fileBrowser.fileList.querySelector('.file-item');
    });
  },
  'directory picker': async ({ app, names, calls, host }) => {
    host.innerHTML = '<div id="dir-picker-list"></div>';
    const { fetch } = window;
    window.fetch = async () => new Response(JSON.stringify({ current: '/', entries: names.map(name => ({ name, path: name })) }));
    try { await app._loadDirectoryListing('/'); } finally { window.fetch = fetch; }
    app._loadDirectoryListing = path => calls.push(path);
    return host.querySelectorAll('.file-item');
  },
  'tag filter': ({ app, names, calls, host }) => {
    app._allTags = names.map(name => ({ name, color: '#112233' }));
    app._activeTagFilter = null;
    app.renderTagFilterBar();
    app.filterByTag = name => calls.push(name);
    host.append(document.getElementById('tag-filter-bar'));
    return [...host.querySelectorAll('.tag-filter-chip')].slice(1);
  },
  'project skills': async ({ app, names, calls, host }) => {
    host.id = 'project-skills-list';
    app.api = async () => ({ global_skills: [], project_skills: names.map((name, id) => ({ id, name })) });
    await app.loadProjectSkills(1);
    app.deleteProjectSkill = (project, id, name) => calls.push(name);
    return host.querySelectorAll('[onclick*="deleteProjectSkill"]');
  },
  'custom tools': async ({ app, names, calls, host }) => {
    host.id = 'project-custom-tools-list';
    app.api = async () => names.map((name, id) => ({ id, name, command: name }));
    await app.loadProjectCustomTools(1);
    app.deleteProjectCustomTool = (project, id, name) => calls.push(name);
    return host.querySelectorAll('[onclick*="deleteProjectCustomTool"]');
  },
  'MCP servers': async ({ app, names, calls, host }) => {
    host.id = 'project-mcps-list';
    app.api = async () => ({ project_mcp_servers: names.map((name, id) => ({ id, name, command: name })) });
    await app.loadProjectMCPServers(1);
    app.deleteProjectMCPServer = (project, id, name) => calls.push(name);
    return host.querySelectorAll('[onclick*="deleteProjectMCPServer"]');
  },
};

const COLORS = {
  '#7aa2f7': '#7aa2f7', '#ABC': '#AABBCC', '#abcd': '#aabbcc', '#11223380': '#112233',
  'red': '#ff0000', ' rgb(10,20,30) ': '#0a141e', 'rgba(10, 20, 30, .5)': '#0a141e', 'hsl(120 100% 50%)': '#00ff00',
  'oklch(100% 0 0)': '#ffffff', 'var(--test-color)': '#010203',
  'rgba(10, 20, 30, 0)': '#0a141e', 'oklch(100% 0 0 / 0)': '#ffffff', 'color(srgb 0.3 0.7 0.95 / 0.02)': '#4db3f2',
  'var(--no-such-color)': '#7aa2f7', 'var(--no-such-color, red)': '#ff0000', 'inherit': '#7aa2f7', 'unset': '#7aa2f7', 'initial': '#7aa2f7',
  'currentColor': '#7aa2f7', 'transparent': '#7aa2f7',
  '#12345': '#7aa2f7', '#1234567': '#7aa2f7', 'nope': '#7aa2f7', '': '#7aa2f7', 'red;background:url(x)': '#7aa2f7',
};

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
      console.log(`  FAIL ${name}: ${String(e.message).split('\n').slice(0, 40).join(' ').slice(0, 900)}`);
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

      const targets = await page.evaluate(() => ['_blank', '_BLANK', '_top', 'other'].map(target => {
        const el = window.structuredView._renderTextBlock({ text: `<a target="${target}" rel="opener" href="https://example.com">x</a>` });
        const a = el.querySelector('a');
        return a.getAttribute('target') && [a.getAttribute('target'), a.rel];
      }));
      check('a link may open a new tab, without a way back, and no other window', () =>
        assert.deepEqual(targets, [['_blank', 'noopener noreferrer'], null, null, null]));

      const ids = await page.evaluate(() => {
        const host = document.createElement('div');
        document.body.prepend(host);
        host.innerHTML = SafeHTML.markdown('<b id="project-skills-list">x</b><a name="app">y</a><input id="docViewer">');
        const taken = ['project-skills-list', 'app', 'docViewer'].filter(id => host.contains(document.getElementById(id)) || document.getElementsByName(id).length);
        host.remove();
        return taken;
      });
      check('an id in the text does not stand in for one of the app', () => assert.deepEqual(ids, []));

      for (const library of ['DOMPurify', 'marked']) {
        const found = await page.evaluate(async ({ sources, library, text }) => {
          const saved = window[library];
          const { _purifier } = SafeHTML;
          window[library] = undefined;
          SafeHTML._purifier = null;
          const out = [];
          try {
            for (const [name, source] of Object.entries(sources)) {
              let el = await eval(`(${source})`)({ id: name, markup: text });
              if (name === 'markdown file') el = fileViewer.overlay; // shown in its code pane
              if (el.querySelector('u') || !el.textContent.includes('<u>plain</u>')) out.push(name);
            }
          } finally { window[library] = saved; SafeHTML._purifier = _purifier; }
          return out;
        }, { sources: Object.fromEntries(Object.entries(RENDERERS).map(([k, v]) => [k, v.toString()])), library, text: 'a <u>plain</u> text' });
        check(`without ${library} the text is shown as text`, () => assert.deepEqual(found, []));
      }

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

      const attr = await page.evaluate(names => names.map(n => {
        const el = document.createElement('div');
        el.innerHTML = `<b onclick="window.__got = '${app._escapeAttr(n)}'"></b>`;
        el.firstChild.click();
        return window.__got;
      }), NAMES);
      check('_escapeAttr keeps every name as it is', () => assert.deepEqual(attr, NAMES));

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

    groups.push((async () => {
      const page = await newPage(browser);
      for (const [name, render] of Object.entries(RENDERERS)) {
        const problems = await page.evaluate(async ({ source, cases }) => {
          const draw = eval(`(${source})`);
          const inspect = root => {
            const found = [];
            for (const el of root.querySelectorAll('*')) {
              if (el.localName === 'template') found.push(...inspect(el.content));
              if (/^(script|iframe|object|embed|base|meta|style|form|noscript)$/i.test(el.localName)) found.push(el.localName);
              for (const { name: attr, value } of el.attributes) {
                if (/^on/i.test(attr)) found.push(attr);
                if (/^attributename$/i.test(attr) && /href/i.test(value)) found.push(`animates ${value}`);
                if (!/^(href|xlink:href|src|action|formaction|data|to|from|values)$/i.test(attr)) continue;
                for (const address of /^values$/i.test(attr) ? value.split(';') : [value]) {
                  let scheme = 'unreadable';
                  try { scheme = new URL(address, location.href).protocol; } catch { /* reported below */ }
                  const image = scheme === 'data:' && el.localName === 'img';
                  if (!image && !/^(https?|mailto):$/.test(scheme)) found.push(`${attr}=${scheme}`);
                }
              }
            }
            return found;
          };
          const problems = [];
          window.__ran.length = 0;
          for (const text of cases) {
            const el = await draw({ id: 'x', markup: text });
            // Drawn a second time from its own HTML, as the document history does.
            const again = document.createElement('div');
            again.innerHTML = el.innerHTML;
            document.body.append(again);
            if (!el.isConnected) document.body.append(el);
            const found = [...inspect(el), ...inspect(again)];
            el.querySelectorAll('a').forEach(a => {
              if (!/^https?:$/.test(a.protocol || '')) a.dispatchEvent(new MouseEvent('click', { bubbles: true }));
            });
            if (found.length) problems.push(`${text} -> ${found}`);
          }
          await new Promise(resolve => setTimeout(resolve, 500));
          if (window.__ran.length) problems.push(`ran ${window.__ran.length} times`);
          return problems;
        }, { source: render.toString(), cases: DISGUISED });
        check(`${name}: disguised markup is inert (${DISGUISED.length} cases)`, () => assert.deepEqual(problems, []));
      }
      await page.close();
    })());

    groups.push((async () => {
      const page = await newPage(browser);
      for (const [name, render] of Object.entries(NAME_LISTS)) {
        const out = await page.evaluate(async ({ source, names }) => {
          window.__ran.length = 0;
          const errors = [];
          const onError = e => { if (e.message) errors.push(e.message); };
          window.addEventListener('error', onError);
          const calls = [];
          const host = document.body.appendChild(document.createElement('div'));
          // The page may hold an element with the id a list looks for.
          for (const id of ['project-skills-list', 'project-custom-tools-list', 'project-mcps-list', 'dir-picker-list']) document.getElementById(id)?.remove();
          const app = window.app;
          const elements = [...await eval(`(${source})`)({ app, names, calls, host })];
          const extra = [...host.querySelectorAll('*')].flatMap(el => el.getAttributeNames()).filter(a => /^on/.test(a) && a !== 'onclick' && a !== 'onchange');
          elements.forEach(el => { el.dispatchEvent(new MouseEvent('mouseover')); el.click(); });
          await new Promise(resolve => setTimeout(resolve, 100));
          window.removeEventListener('error', onError);
          const injected = document.querySelectorAll('[onerror]').length;
          host.remove();
          return { ran: window.__ran.length, errors, extra, injected, calls };
        }, { source: render.toString(), names: NAMES });
        const expected = name === 'parent directory' ? NAMES.map(n => n.replaceAll('/', '')) : name === 'files' ? [...NAMES, ...NAMES] : NAMES;
        check(`${name}: every name reaches its handler as it is (${NAMES.length} cases)`, () =>
          assert.deepEqual(out, { ran: 0, errors: [], extra: [], injected: 0, calls: expected }));
      }

      const colors = await page.evaluate(values => {
        document.documentElement.style.setProperty('--test-color', 'rgb(1, 2, 3)');
        const host = document.body.appendChild(document.createElement('div'));
        return values.map(color => {
          host.innerHTML = app._renderProjectCard({ id: 1, name: 'p', path: '/', type: 'local', tags: [{ name: 't', color }] });
          const style = getComputedStyle(host.querySelector('.tag-chip'));
          return [color, style.color, style.backgroundColor];
        });
      }, Object.keys(COLORS));
      for (const [color, text, background] of colors) {
        const rgb = COLORS[color].slice(1).match(/../g).map(h => parseInt(h, 16)).join(', ');
        check(`tag color "${color}" keeps its text and background`, () =>
          assert.deepEqual([text, background], [`rgb(${rgb})`, `rgba(${rgb}, 0.133)`]));
      }

      const diagram = await page.evaluate(async text => {
        window.__ran.length = 0;
        const out = [];
        for (const show of [
          () => { fileViewer.renderMarkdown(text); return fileViewer.markdownEl; },
          () => { docViewer.openWithContent('Doc', text, { updateURL: false }); return docViewer.contentEl; },
          () => aiChat.addMessage('assistant', text),
        ]) {
          const el = show();
          for (let i = 0; i < 80 && !el.querySelector('.mermaid svg .node'); i++) await new Promise(r => setTimeout(r, 100));
          // A link is judged by its address below; following it would leave the page.
          el.querySelectorAll('.mermaid svg .node').forEach(n => { if (!n.closest('a')) n.dispatchEvent(new MouseEvent('click', { bubbles: true })); });
          out.push({
            drawn: el.querySelectorAll('.mermaid svg .node').length,
            handlers: [...el.querySelectorAll('.mermaid *')].flatMap(n => n.getAttributeNames()).filter(a => /^on/i.test(a)).length +
              el.querySelectorAll('.mermaid script').length,
            links: [...el.querySelectorAll('.mermaid a')].flatMap(a => [a.getAttribute('href'), a.getAttribute('xlink:href')]).filter(href => href && href !== 'about:blank'),
          });
        }
        await new Promise(resolve => setTimeout(resolve, 200));
        return { out, ran: window.__ran.length };
      }, DIAGRAM);
      check('diagram source stays inert', () => assert.deepEqual(diagram, {
        out: Array(3).fill({ drawn: 2, handlers: 0, links: [] }), ran: 0,
      }));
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
