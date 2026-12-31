# Changelog

All notable changes to OpenPoet are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Permissions of automation clients.** Settings > Automation Clients (and
  `GET /api/config/automation-clients`, `PUT .../{id}/scopes`) shows what each
  client of the automation API may do, and grants or removes scopes. A change
  applies to the client's next request, with the same token and no restart; an
  open event stream or wait ends when its scope is removed. Only the signed-in
  person can do it, never a client or a session. Two edits at the same time
  cannot overwrite each other, and each change is recorded. A command refused
  for a missing scope can be sent again with the same idempotency key once the
  scope is granted. See `docs/automation/client-permissions.md`.

- **Artifacts with decisions nobody can answer are refused.** Publishing a
  version whose text leaves more decisions open than it declares as questions
  now fails (`undeclared_decisions`) on every path (sessions, chat, REST, CLI,
  automation; create, update, patch), with the decisions that lack a question
  and an example. `decisions_settled` publishes a document whose decisions were
  all made already, and is recorded with the version. The decision card of an
  artifact now belongs to the session that published the current version, and a
  card the person deleted keeps out only the questions it had. Versions
  published before the upgrade get no new card.

- **Decision queue**: questions from agents, sessions and automation
  clients become cards that reach one person one at a time, ordered by
  urgency, deadline and effort. The web app has a flashcard view at
  `/app/decision/D-N` that takes an option, free text or dictation, then a
  complement. It also has snooze, a quick-only filter and the queue. The
  `decisions.*` automation capabilities (create, update, cancel, get, list,
  desk, next, open, snooze, answer, complement) come with the
  `decision.*` events. Sessions get the MCP tools (`ask_decision`, ...), and a
  session's pending question also becomes a card. A card with urgency now
  sends a notification. `GET /events` takes the same `filter` prefix as
  `/events/await` and `/events/stream`. See `docs/automation/decision-queue.md`.

- **Google Antigravity backend** (`antigravity`, the `agy` CLI). OpenPoet
  drives `agy acp` over the Agent Client Protocol (new agent-agnostic client
  in `internal/acp`), locally or over SSH, with the structured view, the slash
  palette, approvals and agy's questions and forms in OpenPoet modals, live
  model/effort/mode, plans, usage, a stored transcript (read by
  `sessions.messages`), resume, cancel and an inactivity watchdog. OpenPoet
  syncs `AGENTS.md`, `.agents/skills` and `.agents/mcp_config.json`
  (launchers that read the session's MCP servers from the environment
  through `openpoet mcp-exec`, so no secret is written to the workspace).
  - ACP is the only runtime. The native `agy` terminal app is not supported:
    its questions and Esc cancellations reach no hook, so OpenPoet could not
    tell when it waits or stops. A project saved with `"runtime":"cli"` runs
    over ACP, and a sync removes the `.agents/hooks.json` entries and hook
    bridge that runtime used (the user's own hooks stay).
  - Model catalog: a bundled list (from T3 Code's model manifest) until the
    user presses ↻, which runs `agy models`. No page render or setting check
    starts agy, since it signs in to the user's Google account. A model slug
    from the picker (`gemini-4-hydrogen-low`) is applied as agy's base model
    plus that effort. A settings panel in the project form with a Terms of
    Service notice, session defaults, and badges. Sign in once on the host
    with `agy`, or set `GEMINI_API_KEY` in the service environment with
    `auth_method` `gemini-api-key`.
  - Terms of Service suspension (`TOS_VIOLATION`): the turn fails, a
    transcript block shows the appeal link and the session refuses further
    prompts. In full access, a permission request agy still sends gets the
    widest option it offers. An MCP approval is named
    `mcp__<server>__<tool>`.
  - Checked against a real agy 1.5.30 on 2026-12-14.

- **Markdown artifacts**: an artifact version can be markdown instead of HTML
  (`markdown` / `markdown_path` on `openpoet_create_artifact` and
  `openpoet_update_artifact`, and on the REST routes). The source is stored as
  it was sent and rendered into a page inside the artifact sandbox, with
  GitHub-flavored markdown and ```` ```mermaid ```` blocks drawn as diagrams;
  it is versioned, patched, annotated, read and exported (`.md`) like any
  artifact. See [`docs/artifacts.md`](docs/artifacts.md).
- The artifact viewer prints the version shown, which saves it as a PDF, and
  downloads a markdown version as a `.md` file.
- A link clicked inside an artifact is shown in the viewer, in full, with a
  button to open it (inside OpenPoet for an `/app/...` link, in a new tab
  otherwise), instead of loading inside the artifact's frame.
- **Approval in artifacts**: the chat assistant's proposals (memory document,
  tasks, skills, tools) and the verification document of a task are artifacts
  with a review, read in the artifact viewer and decided with the buttons
  under the page. They are not listed among a project's documents. See
  [`docs/artifacts.md`](docs/artifacts.md).
- `read_document` in the chat assistant, which was advertised and not
  implemented.
- **HTML artifacts**: agents publish interactive, self-contained HTML documents
  into the OpenPoet database instead of writing files into the project. Every
  publish is a version and old versions stay readable. Artifacts are linked to
  the project, session and task that produced them and show up in the session
  and task document lists and in a new Artifacts section of the project view.
  See [`docs/artifacts.md`](docs/artifacts.md).
- A sandboxed artifact viewer: the page runs in an iframe that allows scripts
  and nothing else, served with a Content Security Policy that blocks network
  requests and remote resources, so agent-generated HTML cannot reach cookies,
  the session or the OpenPoet API.
- Annotations on artifacts: select text or click an element to leave a note.
  Agents list the open notes and resolve them, and a note made on one version
  is placed again on the next.
- Agent tools for artifacts over MCP, the chat assistant and the CLI
  (`openpoet_create_artifact`, `openpoet_update_artifact`,
  `openpoet_read_artifact`, `openpoet_list_artifacts`,
  `openpoet_list_artifact_annotations`, `openpoet_resolve_artifact_annotation`),
  and the matching Automation API capabilities under `artifacts.*`.
- A built-in `html-artifact` skill with the design guide for artifacts.
- **Questions in artifacts**: an artifact can ask the reader to decide or
  answer something. A version declares its questions in a JSON data block
  (single choice, multiple choice or free text) and marks the page with
  `data-openpoet-question` / `data-openpoet-option`; the reader taps a choice
  and confirms the answers in a new Answers tab of the viewer. Each answer is
  stored as a structured annotation, replaceable and withdrawable, and reaches
  the agent through `openpoet_list_artifact_annotations`, which also names the
  questions still unanswered. See [`docs/artifacts.md`](docs/artifacts.md).
- **Public base URL**: a setting (Config → Settings → Public Address, or
  `OPENPOET_PUBLIC_BASE_URL`) with the address the instance is reached at from
  other devices. Links handed out by OpenPoet are built on it, and its host is
  accepted by the Host guard. See [`docs/links.md`](docs/links.md).
- `openpoet_get_link` (MCP, CLI) and `get_link` (chat assistant): the link that
  opens an artifact, a Doc, a session or a task, ready to pass on. Agents no
  longer have a reason to build a URL on `localhost`. Also `GET /api/links`.
  The artifact and Doc publish results name the shareable link.
- **Publishing an artifact without resending it**: `html_path` on
  `openpoet_create_artifact` and `openpoet_update_artifact` publishes from an
  `.html` file in the session's workspace or temporary directory (read by
  OpenPoet, also over SFTP for a remote project), and the new
  `openpoet_patch_artifact` publishes a version from `{old, new}` replacements
  on the current one. `openpoet_read_artifact` writes the HTML of a version to
  a file with `output_path` (`output_file` in the CLI). Also
  `POST /api/artifacts/{id}/patch`, `POST /api/artifacts/{id}/versions/{n}/export`
  and the `artifacts.patch` Automation API capability. See
  [`docs/artifacts.md`](docs/artifacts.md).
- The artifact tools report the exact size in bytes and the SHA-256 of the
  stored HTML on create, update, patch and read, and whether it is byte for
  byte what was sent.
- A publish says where credential-looking text was masked: how many values,
  and for each the line of the document sent and the kind of text, never the
  value. `dry_run` on create, update and patch checks a document without
  storing it.
- `openpoet_update_artifact` and `openpoet_patch_artifact` take `title` and
  `summary`; an update with only those renames the artifact without publishing
  a version. `openpoet_resolve_artifact_annotation` resolves several
  annotations in one call (`resolutions`).
- A create repeated by the same session with the same title and identical HTML
  within ten minutes returns the artifact already created, so a call that
  timed out can be retried without leaving a duplicate.
- An annotation records the closest `id` or `data-id` of the element it was
  made in. The agent reads which panel a note is about, the viewer shows it,
  and a note made in one tab is no longer drawn on the content another tab
  mounts in the same position.
- `openpoet_list_artifact_annotations` says, for a note made on an earlier
  version, whether its quoted text or element is still in the current version,
  and for a resolved one the version it was resolved on.

### Changed

- **Decision queue**: only the person's own decisions in a session become a
  card: `AskUserQuestion` (codex `requestUserInput` included) and plan
  approvals. Tool and command permissions (Claude Code hooks, codex and ACP
  approvals), workspace trust, bypass-permissions and terminal dialogs no
  longer become a card after the grace period: the session's operator
  answers them. `sessions.escalate_prompt` refuses them with
  `session_question_not_a_card`, a decision card can no longer answer them
  (a card's text was delivered as a deny reason), and migration 103 cancels
  the open cards of that kind. A tool permission in a session an automation
  client created no longer sends the person a push, including Claude
  Code's own "needs your permission" notification.

- **The Docs tools are retired.** `openpoet_create_document` and
  `openpoet_read_document` (and their chat names) are no longer listed to
  agents: `openpoet_create_artifact` with `markdown` publishes a short answer,
  and `openpoet_read_artifact` reads every document id and `plan:<sessionId>`.
  `openpoet_get_link` no longer offers the `document` kind. A call that still
  names a retired tool is answered, with a note saying what to use. The
  managed instruction block, the chat assistant's prompt and the built-in
  `html-artifact` skill (revision 5) say the same; allowlists that granted the
  Docs tools get the artifact tools.
- **Docs become artifacts.** What creates a document (`POST /api/documents`,
  `openpoet_create_document`, `create_document` in the chat, the Automation
  API's `documents.create_temp`) now publishes a markdown artifact, answered
  with a document id and link as before. Existing Docs are copied into
  artifacts on start, with their content, title, links and dates; the Docs
  table is not changed, and `GET /api/artifacts/legacy-docs/report` checks the
  copy against it. See [`docs/artifacts.md`](docs/artifacts.md).
- A document id that stands for an artifact opens the artifact: `/app/doc/<id>`
  redirects to `/app/artifact/<id>`, and `GET /api/documents/{id}`,
  `GET /api/links?kind=document` and `openpoet_read_document` resolve it.
- The chat's "file" cards have their own table instead of being rows of the
  Docs table, and reading a memory document in the chat no longer stores a
  copy of it: its card opens the memory document itself.
- The built-in `html-artifact` skill teaches how to ask questions, tells
  agents to keep the content of tabs in the DOM, and states the sandbox policy.
  An installed copy that was never edited is updated on start; an edited one is
  left as it is.
- An artifact is stored exactly as it was sent: leading and trailing
  whitespace is no longer trimmed, so the reported SHA-256 is the hash of the
  publisher's own file unless credential-looking text was masked.
- The results of `openpoet_update_artifact` and `openpoet_read_artifact` carry
  the artifact's link (and the shareable one when a public base URL is
  configured), as create already did.
- Claude Code sessions get `$OPENPOET_BIN`, the path of the openpoet binary,
  like the other backends: the `openpoet cli call ...` commands named by the
  steering block and the `html-artifact` skill now work there. Remote sessions
  are not given the variable, since the path is on the OpenPoet host.
- The built-in `html-artifact` skill and the steering block teach publishing
  from a file and changing a page with a patch instead of typing the page into
  a tool argument.
- An annotation whose text or element is in a part of the page that is not
  shown (a closed tab or section) is no longer drawn as a badge in the corner
  of the page; the panel marks it "in a closed part".
- "Send to agent" says it is OpenPoet reporting a button press, counts answers
  and notes separately, and asks the agent to act on each one or leave it open
  saying why.
- "Send to agent" leaves a record. Each annotation it announced shows "Sent to
  agent" with the time and the session it went to, and one that was not sent
  yet (written, replaced or reopened after the last send) shows "Not sent to
  agent"; the footer of the panel sums it up. The record is stored
  (`sent_at`, `sent_session_id` on the annotation), so it is still there after
  a reload, and an open viewer follows it live. A send that does not reach the
  session says why and marks nothing. The send is now one server route
  (`POST /api/artifacts/{id}/send-to-agent`, capability
  `artifacts.annotations.send`), which writes the line the session receives.
- A link path opens what it points at. `/app/artifact/<id>` (with `?v=<n>`
  for a version), `/app/doc/<id>`, `/app/session/<id>`, `/app/project/<id>`
  and `/app/task/<project>/<task>` used to load the app on the projects list;
  they are now rewritten into the canonical address and opened, also from a
  notification link. An artifact opened on an older version keeps the version
  in its address.
- Through the tunnel, a device that has to pair first is sent back to the link
  it was opening once the pairing is approved.
- Agents are now steered to publish plans, reports and documentation as HTML
  artifacts. Docs remain for short plain-text answers. The managed instruction
  block in each project is replaced on the next config sync.
- Tool policies written as an allowlist that already grant `create_document` or
  `read_document` are extended with the matching artifact tools on upgrade.
  Policies that allow everything are not changed.

### Fixed

- **Codex model support**: a session whose Codex CLI does not know the chosen
  model now says so at start, with the CLI version and what to do. Remote
  projects were only validated against the CLI on the OpenPoet host. Codex and
  Antigravity warnings, errors and status rows no longer show as assistant
  messages in the structured view.
- **Remote sessions survive SSH drops that last minutes**: a dropped
  remote session (or one whose restore at boot fails to start its runner)
  is reconnected with backoff for about 24 minutes (5s, 15s, 30s, 1m, 2m,
  4m, 8m, 8m) instead of one attempt at +5s, and a session that drops again
  after reconnecting is no longer ended at once. A session that drops 6
  times in 30 minutes is ended as flapping. A user stop or a manual reopen
  during the backoff ends the retries.
- **Codex resume after a dropped SSH connection**: when the transport dies
  without a FIN, the host's sshd keeps the old `codex app-server` alive until
  TCP gives up (~15 min), still holding the thread's writer lock, so the
  resume failed with "already has an active writer". Before resuming on a
  POSIX host, OpenPoet now stops the app-server left by the same session
  (matched by its `OPENPOET_SESSION_ID`).
- **Terminal questions with a wrapped question text**: Claude Code draws an
  AskUserQuestion's text behind a `│` bar at the options' column, right
  above `❯ 1.`. Wrapped over several lines, it was read as extra options, so
  `awaiting_input.options` started with the question lines and
  `sessions.answer_prompt` with `option: 1` picked the wrong answer. The
  options now start at the numbered `1.`, and the question lines go to
  `text`.

### Security

- An artifact's own script cannot answer for the reader. A choice proposed
  from the sandboxed frame is checked against the questions the server stored
  for that version, is only staged, and is saved when the user confirms it in
  the OpenPoet page. Comments and free-text answers are typed in the page and
  never enter the frame. Sessions cannot write answers.
- Rendered artifacts neuter WebRTC. The `webrtc 'block'` CSP directive is
  ignored by Chromium (a peer connection could still gather candidates against
  an external STUN host), so a guard script runs as the first script of every
  rendered document and removes the `RTCPeerConnection` constructors before any
  agent script, closing an outbound channel the CSP fetch directives do not
  govern. The directive stays as defence in depth.

## [0.2.0] - 2026-10-25

### Added

- **Automation API v1** (`/api/automation/v1`): a versioned command API with
  scoped client credentials, explicit approvals, idempotency keys, a typed
  capability registry shared with the UI, a transactional event outbox with
  durable delivery and acknowledgements, Server-Sent Events, snapshots, durable
  work runs and plans, and daily session reports. The contract is published as
  OpenAPI 3.1 in [`api/automation/v1/`](api/automation/v1/).
- Automation capabilities for sessions: read a session's conversation as clean
  text (`sessions.messages`, also exposed as the MCP tool
  `openpoet_session_messages`), switch a live Claude Code session's permission
  mode, close finished sessions, answer pending session questions, reopen
  sessions in error, and wait for a turn with its excerpt.
- An `approvals:waived` scope so a trusted automation client can self-approve
  explicit capabilities.
- Per-session isolated git worktrees (on demand or automatic), including
  moving an already running session into its own worktree.
- File-conflict radar and a synchronous pre-tool-use gate that warn about or
  block concurrent edits of the same files by different sessions.
- **OpenAI Codex backend** running through `codex app-server`, with
  approvals, questions and MCP elicitations surfaced as OpenPoet modals, a
  structured transcript, live rendering of tool calls, and remote SSH support.
- **OpenCode backend** support.
- An isolated OpenAI OAuth provider bridge for Claude Code, for local and
  remote projects (`make provider-helper`).
- Explicit model and reasoning effort for every session, global session
  defaults, a model-aware effort picker, and reporting of both the requested
  and the effective model. Support for the current Claude model lineup.
- Runtime controls for active sessions, and resuming sessions whose turn was
  cut by a restart.
- Git operations for remote SSH projects.
- Windows ConPTY backend for SSH sessions on remote Windows hosts.
- Project scaffolding, Docker Compose controls and remote directory browsing.
- Project selector sorted by recent use, with search and tag filters.
- Structured view: live PTY streaming, optimistic echo, TodoWrite task lists,
  inline AskUserQuestion answers and a working indicator.
- Per-OS command variants for global MCP servers.
- "New Task" option in the task menu.
- A publish guard (gitleaks plus checks for private IPs, internal hosts, home
  paths, OAuth links and forbidden files) run by versioned pre-commit and
  pre-push hooks; see [docs/publish-guard.md](docs/publish-guard.md).
- A mandatory deploy/release gate requiring a clean tree and a commit on `main`
  and `origin/main`; see [docs/deploy-gate.md](docs/deploy-gate.md).
- A dry-run-by-default safe rollout workflow (`ops/safe-rollout`).

### Changed

- The UI and the Automation API now share the same Application Services for
  every mutation, so both paths enforce the same validation and invariants.
- Hardened SQLite concurrency (busy timeout, a WAL read pool, per-session
  input locking) and SSH connection handling.
- Per-session hook and MCP tokens instead of shared credentials.
- Playwright MCP configuration is stored encrypted.
- Upgraded the Claude Agent SDK, go-openai and xterm.js.
- The API contract files moved from `docs/automation/` to `api/automation/`.

### Removed

- Native Windows builds. On Windows, run OpenPoet inside WSL 2. Remote Windows
  hosts over SSH remain supported.
- The experimental multi-session "missions" and coordinator features.

### Fixed

- Long `send_input` text is delivered intact and its delivery is verified;
  automation clients timing out no longer kill or confuse sessions.
- Long voice recordings are no longer lost (chunked upload with local
  persistence), dictations keep their tail, and transcriptions go to the
  field where they were recorded.
- Terminal rendering artifacts on resize, alternate buffer handling, and
  multi-client sizing.
- The MCP HTTP stream is no longer cut every 10 minutes, and expired MCP HTTP
  sessions recover their session ID.
- AskUserQuestion answers reach the agent again, including index-keyed
  answers.
- Codex: failures of `app-server` are surfaced, remote transcripts are
  restored on reopen, message deltas stay merged across tool calls, and ESC
  interrupts the turn.
- Remote sessions start with default SSH keys, a stalled remote start no longer
  freezes OpenPoet, and remote transcript reads are bounded.
- Transcripts with lines over 1 MiB, transcripts under `CLAUDE_CONFIG_DIR`,
  and following a transcript after resume.
- Encrypted credentials with an invalid nonce now return an error instead of
  panicking.
- `localStorage` quota errors no longer break tab persistence.
- Neutral default for `VAPID_EMAIL`.

## [0.1.15] and earlier

See the [GitHub releases](https://github.com/openpoet/openpoet/releases).

[Unreleased]: https://github.com/openpoet/openpoet/compare/v0.2.0...HEAD
[0.2.0]: https://github.com/openpoet/openpoet/compare/v0.1.15...v0.2.0
[0.1.15]: https://github.com/openpoet/openpoet/releases/tag/v0.1.15
