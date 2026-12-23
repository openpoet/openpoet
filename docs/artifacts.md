# HTML artifacts

An artifact is an interactive HTML document that an agent publishes into
OpenPoet: one self-contained page (inline CSS and JavaScript) stored in the
OpenPoet database, never in the project directory. The user opens it in a
sandboxed viewer, annotates the parts that should change, and the agent reads
those notes, publishes a new version and resolves them.

Use it for plans, reports and documentation. A short plain-text answer is an
artifact too, published as markdown (see [Markdown artifacts](#markdown-artifacts)).
Artifacts are the one format of documents in OpenPoet: the older Docs were
copied into artifacts and their tools are retired (see
[Docs become artifacts](#docs-become-artifacts)).

## What is stored

| Table | Holds |
| --- | --- |
| `artifacts` | Title, summary, status (`active` / `archived`), current version, and the links to the project, session, task and chat conversation that produced it |
| `artifact_versions` | The content of every version (an HTML document, or markdown source: see [Markdown artifacts](#markdown-artifacts)), with its format, size, SHA-256, change note and author. Versions are never rewritten or deleted |
| `artifact_annotations` | The user's notes: the version they were made on, where they point (a text quote or an element), the note, and its resolution. Also the user's answers to the questions an artifact asks (`kind = 'answer'`) |
| `artifact_questions` | The questions each version declares for the reader |
| `artifact_reviews` | The approval state of an artifact that waits for the user's decision (see [Artifacts that wait for a decision](#artifacts-that-wait-for-a-decision)). A plain document has no row |

Rules the server enforces on every publish:

- The content must be an HTML document (or markdown, published as such), valid
  UTF-8, at most **2 MiB** per version.
- The HTML is stored exactly as it was sent, and the publish result carries its
  size in bytes and its SHA-256.
- Credential-looking text (`password=…`, `api_key: …`, private keys) is masked
  as `[REDACTED]`, as in Docs. That is the one case in which the stored HTML
  differs from the input. Because masking inside a script can break it, the
  publish result says how many values were masked and where: the line of the
  document that was sent and the kind of text (the keyword, never the value),
  for up to 50 places.
- A create repeated by the same session with the same title and identical HTML
  within ten minutes returns the artifact the first call created
  (`duplicate: true`, HTTP 200) instead of a second one, so a call that timed
  out on the caller's side can be retried.
- `dry_run: true` on a create, update or patch validates the document and
  answers what would be stored (size, hash, questions, masking, the version it
  would create) without storing anything.
- An update names the version it was based on (`base_version`). If the artifact
  has moved on, the update is refused with a conflict that names the current
  version; nothing is overwritten.
- Publishing HTML identical to the current version stores nothing.
- A missing project or task link is derived from the publishing session.

## Sandbox

The HTML is written by an agent, so it is treated as hostile. It is never
inserted into the OpenPoet page.

1. **Sandboxed iframe.** The viewer loads the artifact in
   `<iframe sandbox="allow-scripts">`. Scripts run, in an opaque origin: no
   cookies, no storage, no access to the OpenPoet page, no popups, no form
   submission, no top-level navigation, no downloads.
2. **Content Security Policy on the response.** `GET /api/artifacts/{id}/render`
   is the only route that returns an artifact as `text/html`, and it always
   sends:

   ```
   sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline';
   style-src 'unsafe-inline'; img-src data: blob:; font-src data:;
   media-src data: blob:; connect-src 'none'; form-action 'none';
   base-uri 'none'; frame-src 'none'; child-src 'none'; worker-src 'none';
   object-src 'none'; webrtc 'block'; frame-ancestors 'self'
   ```

   `connect-src 'none'` blocks `fetch`, XHR and WebSockets, including to the
   OpenPoet API; no script, style, font or image can be loaded from any host.
   The `sandbox` directive keeps the artifact sandboxed when the URL is opened
   directly in a tab. Errors on this route carry the same headers.
3. **No credential on the route.** The route is under `/api/`, where the
   UI-cookie middleware never plants the UI secret, and the response sets no
   cookie. It also sends `X-Content-Type-Options: nosniff`,
   `Referrer-Policy: no-referrer`, `Cache-Control: no-store`,
   `Cross-Origin-Resource-Policy: same-origin` and a `Permissions-Policy` that
   denies camera, microphone, geolocation and clipboard.

4. **WebRTC is neutered in the document.** Peer connections are outside the CSP
   fetch directives, and `webrtc 'block'` is ignored by Chromium (it was
   confirmed to gather server-reflexive candidates against an external STUN
   host), so a guard script injected as the **first** script of every rendered
   document removes `RTCPeerConnection`, `webkitRTCPeerConnection`,
   `mozRTCPeerConnection` and `RTCDataChannel` before any agent script runs. The
   sandbox already blocks nested frames and workers (`frame-src`, `child-src`,
   `worker-src` are `'none'`), so there is no other context to re-obtain them.
   `webrtc 'block'` stays in the CSP as defence in depth. The guard is injected
   right after a leading `<!doctype>`, so a standards-mode document keeps
   standards mode.

What remains possible, because CSP does not govern it:

- An artifact can navigate its own frame to another URL, which can disclose the
  artifact's own content to that URL.

In this case the only data available to the artifact is its own content, which
the agent wrote. Nothing from OpenPoet is ever placed in the frame: annotation
text, in particular, stays in the page.

An agent session cannot write annotations (they are the reviewer's notes, and
agents are told to read them as the user's feedback); it can list, resolve and
reopen them. Titles and change notes are stored as one line of printable text.
The viewer's download hands the browser the HTML as `application/octet-stream`,
so a browser that opens the blob instead of saving it does not run the artifact
in the OpenPoet origin.

`tests/artifact-viewer-smoke.js` publishes an artifact that tries each way out
(cookies, storage, the API, the internet, the parent page, popups, remote
images and scripts) and checks that all of them fail, in the viewer and when
the render URL is opened directly.

## Markdown artifacts

A version has a format: `html` (a complete HTML document, the default) or
`markdown`. A markdown version is published with `markdown` or `markdown_path`
in place of `html` / `html_path`, and is for a document that is plain prose: a
short answer, notes, a list.

- **Stored as its source.** `artifact_versions.content` holds the markdown
  exactly as it was sent (masking aside), with its size and SHA-256. Reading,
  exporting and downloading a version give that source back; a patch edits it
  and keeps the format. A version may be in another format than the one before
  it.
- **Rendered on the server, shown in the sandbox.** `GET
  /api/artifacts/{id}/render` turns the markdown into a page on every request:
  GitHub-flavored markdown (tables, task lists, strikethrough, autolinks), a
  line break for each newline, headings with ids, in a small document with its
  own stylesheet (both themes, phone width, print). The page goes through the
  same route, headers, guard and bridge as an HTML artifact. Raw HTML written
  in the markdown is kept, and that is only acceptable because the result is
  never placed in an OpenPoet page: no JSON endpoint returns rendered markdown.
- **Annotations are checked on the rendered page.** The reader annotates the
  page, so whether a quoted passage is still in a later version is decided on
  the rendered text, not on the source (`**bold** text` reads as `bold text`).
  The rendering is pinned by a test (`TestRenderArtifactMarkdownIsPinned`):
  upgrading the renderer is a deliberate change, because it can move the
  anchors of existing annotations.
- **Mermaid.** A ```` ```mermaid ```` block is drawn as a diagram inside the
  frame. The frame has no network, so the vendored `mermaid.min.js` is inlined
  in the page, and only when the version has such a block. A block mermaid
  cannot parse stays on the page as its source.
- **No questions.** Questions are a data block and marked elements of an HTML
  page; a markdown version declares none.
- **Size.** The 2 MiB limit applies to the source.

### Printing (PDF)

The viewer's print button saves any artifact as a PDF through the browser's
print dialog. The frame an artifact is read in cannot open that dialog, and
the OpenPoet page cannot print a frame of another origin, so the version is
loaded once more for printing:

- `GET /api/artifacts/{id}/render?v=n&print=1` sends the same policy with
  `sandbox allow-scripts allow-modals`, and a print step in place of the
  annotation bridge. The step waits for the page (and its diagrams), opens the
  print dialog and tells the page when it closed.
- The viewer loads that URL in a separate hidden frame with
  `sandbox="allow-scripts allow-modals"` and removes it afterwards.

`allow-modals` also lets the artifact's own scripts open `alert`, `confirm`
and `prompt`. It is granted to that response alone, after the user asked to
print; the frame the artifact is read in never has it.

### Links

A link in an artifact that points outside the document cannot be followed in
the frame (the browser would load the target there, in place of the
artifact). The bridge reports the click and the viewer shows the address, in
full, with a button to open it: an `/app/...` link path opens inside OpenPoet,
an `http(s)` or `mailto` address opens in a new tab without a handle on the
OpenPoet page. Nothing opens without that click on the viewer's own button,
since the message can also be sent by the artifact's script. Links inside the
document (`#section`), relative links and other schemes are not offered.

### Schema and rollback

Migration V87 adds `artifact_versions.format TEXT NOT NULL DEFAULT 'html'`.
Every reader of the table names its columns, so a binary from before V87 runs
on the migrated database without any change; it would show a markdown version
as raw text in the sandbox. To remove the column as well:

```sql
ALTER TABLE artifact_versions DROP COLUMN format;
UPDATE schema_version SET version = 86;
```

Run it only with the server stopped, and only while no markdown version is
worth keeping: without the column a markdown version is read as HTML.

## Artifacts that wait for a decision

Some artifacts are published by OpenPoet itself for the user to decide on. They
are markdown artifacts with a **review** (`artifact_reviews`): what is decided
(`kind`) and where the decision stands (`pending`, `approved`, `rejected`).

| Kind | What it is | Decided by |
| --- | --- | --- |
| `memory` | A change to a project's memory document, proposed by the chat assistant or by a session (`openpoet_update_memory_doc`) | The buttons under the artifact |
| `task` | Tasks to create, change or delete | The buttons under the artifact |
| `skill` | A project skill to create or change | The buttons under the artifact |
| `tool` | A project tool to run; approving runs it | The buttons under the artifact |
| `verification` | The verification document of a task that awaits approval | Approving or rejecting the task |

- **Read and decided in the artifact viewer.** The viewer shows the state of
  the review under the page, and for a proposal the buttons that decide it.
  They call the routes that existed for Docs (`/api/memory-doc/…`,
  `/api/task-proposal/…`, `/api/skill-proposal/…`, `/api/tool-proposal/…`),
  with the artifact's id. A decision applies once: the review goes from
  `pending` to its outcome in the same transaction as what it applies.
- **Not listed as documents.** Listings (`GET /api/artifacts`,
  `openpoet_list_artifacts`, the project view) leave reviewed artifacts out;
  `include_reviewed=1` lists them. A task's verification document is listed
  with the documents of its task.
- **A proposal belongs to its conversation.** It is linked to the chat message
  that made it, shows as a card under that message, is reported to the
  assistant once decided, and is deleted with the conversation. The documents
  a conversation published are not.
- **What approving applies is kept in memory.** After a restart a pending
  proposal can no longer be approved (the route answers that it is not
  pending); the assistant has to propose again. This is how proposals already
  worked as Docs.

### Document ids that stand for an artifact

Proposals and verification documents used to be Docs, and are still named by a
bare id where a Doc id was: on a chat card, in a task's `verification_doc_id`,
in the `/app/doc/<id>` link a tool result carries. Whatever reads a document by
id finds the artifact:

- `GET /api/documents/{id}` answers with `artifact_id`, `format`, `review` and
  the source of the current version; the UI then opens the artifact viewer.
- `GET /app/doc/{id}` redirects to `/app/artifact/<id>`, and
  `GET /api/links?kind=document` returns that link.
- `openpoet_read_artifact` (and `read_artifact` in the chat assistant) read it
  by that id.

An id is resolved in this order: a Doc copied into an artifact
(`artifact_legacy_docs`, filled when Docs are migrated) is that artifact; a Doc
that was not copied stays a Doc; otherwise an id that is the id of an artifact
is that artifact.

The "file" cards of a chat (a file of a project the assistant pointed at) were
rows of the Docs table too. They are not documents and have their own table,
`ai_chat_file_cards`.

## Docs become artifacts

Docs (rows of `temp_documents`) are the older document format: markdown, no
versions, no annotations. Artifacts replace them.

**What creates a document creates an artifact.** `POST /api/documents` and the
Automation API's `documents.create_temp` publish a markdown artifact. They
answer as before, with a document id and a `/app/doc/<id>` link; the id is the
artifact's, and the link redirects to it.

**The Docs tools are retired.** `openpoet_create_document` and
`openpoet_read_document` (`create_document` and `read_document` in the chat
assistant) are not listed to any agent. `openpoet_create_artifact` with
`markdown` publishes what `create_document` did, and `openpoet_read_artifact`
reads every id `read_document` took: an artifact id, a document id and
`plan:<sessionId>`. `openpoet_get_link` no longer offers the `document` kind,
and still answers it. A call that names a retired tool is answered all the
same, with a note saying what to use, so a session that started before the
change or an instruction written before it does not fail; the call is subject
to the tool policy under the retired name. Migration V89 adds the artifact
tools to every allowlist that granted the Docs tools (it only edits stored
policies, adds names, and can run again).

**Existing Docs are copied, never changed.** On every start the server copies,
beside itself and without waiting, each Doc that has no artifact yet
(`MigrateLegacyDocsToArtifacts`). `temp_documents` is not modified or deleted
by anything. `artifact_legacy_docs` records which artifact each Doc became. A
Doc becomes:

- a markdown artifact with one version, holding the content, the title, the
  summary and the links to its conversation, task and session, and created at
  the Doc's own time;
- with credential-looking text masked in the content, the title and the
  summary, as in any artifact. A Doc was stored as it was written and masked
  every time it was read; an artifact is masked once, when it is stored. Apart
  from that the content is the Doc's, byte for byte, and the Doc keeps the
  original. Copies made by a release that did not mask yet are masked by the
  next start, as long as they still hold exactly what their Doc holds;
- under the Doc's id when no artifact has it, so a task's
  `verification_doc_id` and stored `/app/doc/<id>` links keep working (they
  resolve through the map in any case);
- in the project of its task, or else of its session, when either still
  exists: a Doc has no project of its own;
- authored by `session:<id>` when the Doc names a session and by
  `system:doc-migration` otherwise: a Doc has no author of its own;
- with a review when it was a proposal or a verification document, carrying
  the status it had. A snapshot of a memory document made for viewing
  (`Memory Doc: <project> (v3)`) is a plain document.

File cards (`status = 'file'`) are not documents and are not copied. Docs have
no versions or comments, so there is no history to carry over.

A copied Doc is listed once, as its artifact: the task, session and
conversation listings leave the Doc out. A Doc that is not copied yet still
opens as a Doc.

**Checking the copy.** `GET /api/artifacts/legacy-docs/report` only reads. It
answers with how many Docs there are, how many have an artifact and how many
do not yet, what they became (`by_kind`), how many got another id, how many
hold masked text (`masked`), and whether every task's `verification_doc_id`
still leads to a document. For each copied Doc it compares version 1 of the
artifact with what the Doc becomes (content after masking, size, hash, title,
summary, creation time, task, session, conversation) and lists the ones that
differ by id and field, never by title or content. An artifact that still
shows text the mask would hide is listed as differing. Run it right after the
copy: an artifact renamed since is reported as differing too.

To rehearse the copy on a **copy** of a database before a release:

```
OPENPOET_LEGACY_DOCS_REHEARSAL_DB=/path/to/copy.db \
  go test ./internal/application/ -run TestLegacyDocMigrationRehearsal -v
```

It migrates the schema of that file, copies its Docs and prints the report
(counts only). Never point it at a database in use.

**Undoing the copy.** The Docs are untouched, so undoing means removing the
artifacts that were copied from them. With the server stopped:

```sql
DELETE FROM artifact_versions    WHERE artifact_id IN (SELECT artifact_id FROM artifact_legacy_docs);
DELETE FROM artifact_annotations WHERE artifact_id IN (SELECT artifact_id FROM artifact_legacy_docs);
DELETE FROM artifact_questions   WHERE artifact_id IN (SELECT artifact_id FROM artifact_legacy_docs);
DELETE FROM artifact_reviews     WHERE artifact_id IN (SELECT artifact_id FROM artifact_legacy_docs);
DELETE FROM artifacts            WHERE id          IN (SELECT artifact_id FROM artifact_legacy_docs);
DELETE FROM artifact_legacy_docs;
```

This also removes versions and annotations added to those artifacts since the
copy. A binary that still copies Docs on start would copy them again: undo the
copy together with going back to a binary from before it.

### Schema and rollback

Migration V88 adds three tables (`artifact_reviews`, `artifact_legacy_docs`,
`ai_chat_file_cards`) and two indexes, and changes no existing table. A binary
from before V88 runs on the migrated database, with two visible effects:
proposals and verification documents published since show up as ordinary
artifacts in listings, and a task's "View Document" does not open a
verification document that is an artifact. To remove the tables as well:

```sql
DROP TABLE artifact_reviews;
DROP TABLE artifact_legacy_docs;
DROP TABLE ai_chat_file_cards;
DROP INDEX idx_artifacts_conversation;
UPDATE schema_version SET version = 87;
```

Run it only with the server stopped. The artifacts themselves stay; to remove
the proposals and verification documents too, delete them first, by the ids in
`artifact_reviews` (from `artifact_versions`, `artifact_annotations`,
`artifact_questions` and `artifacts`).

## Annotations

The page cannot reach into the sandboxed frame, so the server appends a small
bridge script when it serves an artifact. The bridge is not stored with the
artifact and gets no extra capability; it talks to the page with `postMessage`.

- In annotate mode, selecting text or clicking an element reports an **anchor**
  to the page: a text quote with the characters around it and its offsets, or
  an element selector with its tag and label. While annotate mode is on, clicks
  do not reach the artifact's own handlers.
- The note is typed in the OpenPoet page and stored through the API. **Its text
  is never sent into the frame.** The frame only receives anchors, ids and
  statuses, to draw numbered highlights in a layer of its own, outside the
  artifact's DOM.
- The bridge shares the frame with the artifact's scripts, so the page treats
  every message as untrusted: it checks the sender and the shape, renders
  quotes as text, and opens the note composer only while the user has annotate
  mode on.
- An annotation belongs to the version it was made on. On another version it is
  placed again by its quote and context; when it no longer matches, the panel
  marks it "not in this version" and it stays open.
- An anchor also records `near`: the closest `id` or `data-id` at or above the
  annotated element (`#stage-2`, `[data-id="TM8"]`), and its selector starts at
  a unique `data-id` as it does at a unique `id`. A page made of tabs or panels
  usually marks each one that way. The agent is told which panel a note is
  about, the panel shows it next to the note, and an element note is placed
  only inside that panel: a page that mounts one tab at a time puts different
  content at the same position, and the note belongs to one of them.
- A note whose text or element is in the page but not rendered (a closed tab, a
  collapsed section) is not outlined; the panel marks it "in a closed part".

The viewer places annotations in the rendered page. The server does not render
anything, so for the agent it checks the stored HTML instead:
`GET /api/artifacts/{id}/annotations?placement=1` adds, to each note made on an
earlier version, whether its quoted text is still in the text of the current
version, or whether the `id` / `data-id` its element sits in is still in the
markup (`placement: {version, checked, found}`; `checked` is false when there
was nothing to look for), and to each resolved annotation the version that was
current when it was resolved (`resolved_on_version`). The agent tools use it.
- **Send to agent** (`POST /api/artifacts/{id}/send-to-agent`) types a short
  message into the session that published the artifact, asking it to read the
  open annotations. The server writes the message: it starts with `[OpenPoet]`,
  says how many answers and notes are open, and carries none of their text.
- A send leaves a record on every annotation that was open: `sent_at` and
  `sent_session_id`. The panel shows it on each note ("Sent to agent", the
  time, the session) and marks the ones the agent has not been told about
  ("Not sent to agent"); because it is stored, it is the same after a reload.
  The record is written only after the line was typed into the session, so a
  send that fails (the session is not running, for instance) marks nothing and
  the panel says why. An annotation loses the record when it changes after the
  send: an answer that is replaced, a resolved annotation that is reopened.
  "Sent" means the line reached the session's input; it does not say the agent
  has acted on it, which is what resolving an annotation records.

## Questions and answers

An artifact can ask the reader to decide or answer something, and get the
answer back as structured data instead of a free note.

**Declaring.** A version declares its questions in one JSON data block:

```html
<script type="application/json" id="openpoet-questions">
{"questions":[
  {"id":"D1","prompt":"What do we call it?","type":"single",
   "options":[{"id":"a","label":"Routine"},{"id":"b","label":"Automation"}]},
  {"id":"D2","prompt":"Which triggers ship first?","type":"multi","comment":false,
   "options":[{"id":"form","label":"Form"},{"id":"chat","label":"Chat"}]},
  {"id":"NOTES","prompt":"Anything else?","type":"text"}
]}
</script>
```

- `type` is `single` (exactly one option), `multi` (one or more) or `text`
  (free text). Without it, a question with options is `single` and one without
  is `text`. `comment: false` removes the comment box of a choice.
- `status` is `open` (the default), `deferred` (put off on purpose) or
  `decided` (settled outside the artifact). Only an open question waits for
  the person: a deferred or decided one keeps no decision card open. Record a
  deferral this way, not only in the text of the page.
- Ids are 1 to 64 letters, digits, `_`, `-`, `.` or `:`. At most 200 questions
  and 30 options per question; a prompt of up to 500 characters and a label of
  up to 300.
- The server reads the block when the version is published and stores the
  questions with that version. A block that is present but malformed refuses
  the publish (`invalid_artifact_questions`) with a message that says what is
  wrong. The publish result reports how many questions were declared.

**Decisions left as text are refused.** A decision that is only text cannot be
answered and gets no decision card, so create, update and patch (dry run
included; REST, MCP, chat and automation alike) refuse a version that leaves
more decisions open than it declares questions: `undeclared_decisions`, with
the decisions that lack a question and a block to paste. What the check reads:

- A heading about decisions ("Decisões em aberto", "Open questions", "Para
  decidir"), and under it each sub-heading, list item or table row; or three or
  more lists of lettered options with one marked as recommended, anywhere.
- An entry that says it is settled ("Decidido em 12/12", "approved") does not
  count, and neither does a section that says nothing waits.
- A decision inside the element of a declared question is that question. The
  questions the static markup does not place (a script builds them) each cover
  one other decision. `deferred` and `decided` questions count as declared.
- Markdown cannot declare questions, so such a document is published as HTML.

The one way around it is `decisions_settled` (20 to 1000 characters), for a
document that leaves nothing to decide: who made each decision and when, or
what the text is when it is no decision. It is stored with the version (`artifact_decision_exemptions`), shown in the version
history as `decisions_settled`, and logged. A decision card is not accepted
as the reason: one named by number (D-N) must exist and be answered, and one
mentioned without its number is refused (`invalid_decisions_settled`). What the
server itself publishes (proposals, verification documents) is not checked.

**Marking the page.** The element of a question carries
`data-openpoet-question="<id>"`, each choice inside it
`data-openpoet-option="<id>"`, and a control that opens a free-text answer
`data-openpoet-answer`. The elements may be created by script. The bridge sets
`data-openpoet-selected` on the chosen options and
`data-openpoet-answered="pending"` or `"saved"` on the question, with the
matching ARIA state, and `data-openpoet-host` on `<html>`: these are the only
attributes it sets on the artifact's elements. A script can also call
`window.openpoet.answer(question, option)` and `window.openpoet.ask(question)`,
and listen to `openpoet:answers` on `document`.

**Answering.** A tap on a choice marks it. Marked answers wait in the
**Answers** tab of the panel, where the questions of the version are native
controls of the OpenPoet page; a bar over the artifact says how many are
waiting. They are saved together when the user presses **Confirm** there.
Waiting answers survive a reload (they are kept in the page's session storage).
In annotate mode a click annotates instead.

**What is stored.** An answer is an annotation of kind `answer`: the question,
the options chosen (with the labels they had) and a comment, or the text of a
free-text answer. A question of an artifact has one open answer: answering
again replaces it, and it can be withdrawn. An answer the agent resolved stays
as the record; answering that question again opens a new one. Answers are
listed with the notes, count as open annotations, and one whose question a
later version no longer asks is flagged "not in this version".

**Trust.** The bridge shares the frame with the artifact's scripts, so a
message from the frame proves nothing about what the user did.

- A proposal from the frame can only name a question and an option that the
  server stored for that version; anything else is ignored. The server checks
  again when the answer is saved.
- Nothing is stored on a proposal. An answer exists only after the user
  confirms it in the OpenPoet page, which shows the question and the chosen
  option from the server's list, not from the frame.
- Comments and free-text answers are typed in the OpenPoet page and are never
  sent into the frame. The frame learns which option ids are chosen, so the
  artifact can show them.
- A proposal never changes what the user typed.
- A session cannot answer or withdraw an answer, and the notes route refuses a
  question anchor: the answer route is the only way an answer is written.

## API

| Method and route | Purpose |
| --- | --- |
| `POST /api/artifacts` | Publish a new artifact (`title`, one of `html`, `html_path`, `markdown`, `markdown_path`, `summary`, optional `project_id`, `task_id`, `conversation_id`, `session_id`) |
| `GET /api/artifacts?project_id=&session_id=&task_id=&include_archived=&include_reviewed=` | List artifacts, without HTML. Proposals and verification documents are left out unless `include_reviewed=1` |
| `GET /api/artifacts/{id}` | Metadata, version history (size and SHA-256 of each version), open-annotation count, `review` when it waits for a decision, `link` and `url` |
| `PUT /api/artifacts/{id}` | Publish a new version (one of `html`, `html_path`, `markdown`, `markdown_path`, `base_version`, `change_note`, optional `title`, `summary`, `dry_run`) |
| `POST /api/artifacts/{id}/patch` | Publish a new version from replacements (`base_version`, `edits: [{old, new, replace_all}]`, `change_note`, optional `title`, `summary`, `dry_run`) |
| `PATCH /api/artifacts/{id}` | Change `title`, `summary` or `status` |
| `GET /api/artifacts/{id}/versions/{n\|current}` | One version with its `format` and content (the HTML, or the markdown source), as JSON |
| `POST /api/artifacts/{id}/versions/{n\|current}/export` | Write the content of a version to a file in the calling session's workspace (`path`: an `.html` file, or `.md` for a markdown version) |
| `GET /api/artifacts/{id}/render?v=n` | The sandboxed document for the viewer; with `&print=1`, the document to print |
| `GET /api/artifacts/{id}/annotations?status=open\|resolved\|all&placement=1` | List annotations; with `placement=1`, whether each older note still applies to the current version |
| `POST /api/artifacts/{id}/annotations` | Create an annotation (`version`, `anchor`, `body`) |
| `POST /api/artifacts/{id}/annotations/{annotationId}/resolve` | Resolve, with an optional `resolution_note` |
| `POST /api/artifacts/{id}/annotations/{annotationId}/reopen` | Reopen |
| `POST /api/artifacts/{id}/send-to-agent` | Tell the publishing session about the open annotations and record the send on them (`session_id`, `sent_at`, `sent`, `annotations` in the answer) |
| `GET /api/artifacts/{id}/questions?v=n` | The questions a version declares |
| `PUT /api/artifacts/{id}/answers` | Save answers (`version`, `answers: [{question, options, text, comment}]`): all of them or none |
| `DELETE /api/artifacts/{id}/answers/{questionId}` | Withdraw the open answer to a question |

A caller authenticated as a session is always attributed to its own session.
Artifacts also appear in the session and task document listings with ids of
the form `artifact:<id>` and type `artifact`.

A create, update or patch answers with `version`, `created`, `size_bytes` and
`sha256` (the exact size and hash of the stored HTML), `redacted` (with
`redaction_count` and `redactions: [{line, kind}]`), `link` and `url`. The HTML is stored as it was sent: `sha256` is the hash of the input
unless `redacted` is true.

### Publishing without resending the document

A large page passed inline costs its whole size on every revision. Three
things avoid that:

- **`html_path`**, on create and update: the path of an `.html` file that
  OpenPoet reads. It is resolved for the calling session, on the machine that
  session runs on (the local disk, or over SFTP for a remote project): a
  relative path is resolved against the session's working directory, and the
  file has to be inside that directory or the machine's temporary directory
  once symbolic links are followed. Only a regular `.html` or `.htm` file of at
  most 2 MiB is read. A request that is not attributed to a session is
  refused, and so is a remote Windows project. OpenPoet reaches that machine
  with the OS account the session runs as, so this reads nothing the session
  could not read itself.
- **Patch**: the server applies `edits` in order to the HTML of
  `base_version`, which must be the current version. Each `old` has to match
  exactly and once (or every occurrence with `replace_all`); if one does not,
  nothing is published and the error names the edit. An edit written with LF
  line breaks matches a document stored with CRLF.
- **Export**: the HTML of a version is written to a file under the same rules
  as `html_path` (the directory must exist; only a regular file is replaced),
  and the answer has the path, size and hash, never the HTML.

## Agent tools

They are the document tools of OpenPoet, available to sessions over MCP,
to the chat assistant, and through `openpoet cli call`.

| Tool | Arguments |
| --- | --- |
| `openpoet_create_artifact` | `title`, `html_path` or `html` (for a markdown artifact, `markdown_path` or `markdown`), `summary`, `task_id`, `dry_run` |
| `openpoet_update_artifact` | `artifact_id`, `html_path` or `html` (or `markdown_path` / `markdown`), `change_note`, `base_version`, `title`, `summary`, `dry_run`. With only `title` / `summary`, it renames without publishing a version |
| `openpoet_patch_artifact` | `artifact_id`, `base_version`, `edits` (`[{old, new, replace_all}]`), `change_note`, `title`, `summary`, `dry_run` |
| `openpoet_read_artifact` | `artifact_id`, `version`, `output_path` (write the HTML to a file; the markdown, to a `.md` file, for a markdown version) or `include_html` (return it) |
| `openpoet_list_artifacts` | `project_id`, `task_id`, `session_id`, `include_archived` |
| `openpoet_list_artifact_annotations` | `artifact_id`, `status` (default `open`). Lists notes and answers, and names the questions of the current version that have no open answer. Each note names the panel it was made in and, when it was made on an earlier version, whether it still applies to the current one |
| `openpoet_resolve_artifact_annotation` | `artifact_id`, and either `resolutions` (`[{annotation_id, resolution_note}]`, several in one call) or `annotation_id` with `resolution_note`. One that fails does not undo the others; the result names it |

The link that opens an artifact for someone else comes from `openpoet_get_link`
(see [`links.md`](links.md)); the results of create, update, patch and read
carry it when a public base URL is configured.

Every publish result states the exact size and SHA-256 of the stored HTML and
whether it is byte for byte what was sent, and `openpoet_read_artifact` lists
them for each version.

`html_path` and `output_path` are for sessions (see above). The chat assistant
has no workspace and refuses them. `openpoet_patch_artifact` works everywhere.

Through the CLI, `html_file` publishes a document from a local file and
`output_file` saves the HTML of a version to one. The CLI runs as the user and
reads and writes the file itself, anywhere on the machine:

```bash
openpoet cli call openpoet_create_artifact '{"title":"Plan","html_file":"/tmp/plan.html"}'
openpoet cli call openpoet_read_artifact '{"artifact_id":"1a2b3c4d","output_file":"/tmp/plan.html"}'
```

Only the CLI honors `html_file` and `output_file`; the MCP server never opens
a path named by a client. Sessions started by OpenPoet have the binary in
`$OPENPOET_BIN` (not on a remote host, where it does not exist).

Tool policies written as an allowlist name every tool they grant. On upgrade,
allowlists that already grant `create_document` get the publishing tools,
those that grant `read_document` get the reading tools, and those that grant
`update_artifact` get `patch_artifact`. With the Docs tools retired, V89 does
it once more for allowlists written since. Policies that allow
everything are not touched. Remove the tools in the tool policy settings to opt
a project out.

Automation API capabilities (`artifacts.list`, `artifacts.get`,
`artifacts.get_version`, `artifacts.create`, `artifacts.update`,
`artifacts.patch`, `artifacts.update_meta`, `artifacts.annotations.list`, `.create`, `.resolve`,
`.reopen`, `.send`, `artifacts.questions.list`, `artifacts.answers.save`, `.withdraw`)
use the `documents:read` and `documents:write` scopes. Every artifact they
return carries `link` and `url`, the web address on the configured public base
URL (see [Links](links.md#automation-api)). One automation
command is limited to the Automation API's 1 MiB request body, so larger
documents are published through the REST route or the MCP tools.

## How agents are steered to use it

- The managed instruction block that OpenPoet syncs into every harness
  (`.claude/CLAUDE.md`, `AGENTS.md`, Copilot and ACP instructions) tells agents
  to publish plans, reports and documentation as HTML artifacts, and a short
  plain-text answer as a markdown artifact, through the same tool. The block
  is replaced in place on every sync, so projects pick the wording up when
  their next session starts.
- The built-in `html-artifact` skill is the design guide: what the sandbox
  enforces, how to structure a page with navigation, visual components, inline
  charts and restrained motion, how to keep it easy to annotate, how to ask
  the user questions, and the review loop. It is registered once; edit or
  delete it like any other skill. When the guide changes in a release, a copy
  that was never edited is replaced by the new text (the old one is kept as a
  skill version); an edited or deleted one is left as it is.
