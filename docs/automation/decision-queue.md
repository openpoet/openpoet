# Decision queue

The decision queue turns questions from agents, sessions and connectors into
cards that reach one person, one card at a time. Every card waits in a single
global queue and is answered in the web app (`/app/decision/D-N`), or through
any channel a connector builds on the capabilities below. When a card is
answered, its owner learns about it through an event, and the answer
authorizes only what the card asked.

## Card fields

| Field | Rules |
|---|---|
| `question` | One short question, up to 200 characters. |
| `context` | Self-contained, 40 to 700 characters. Secrets are masked. Written to be read in seconds: what is at stake first, short paragraphs one per line, `- ` items for parallel facts; it repeats neither the question nor who asks (the card shows both). A card OpenPoet writes itself (an artifact's questions, a session's prompt, the end of a turn) takes up to 4000 characters, option labels up to 300 and consequences up to 1000, so a text written elsewhere never arrives cut. |
| `kind` | `choice`, `yes_no`, `open` or `read`. The Portuguese aliases are `escolha`, `sim_nao`, `aberta` and `leitura`. |
| `options` | 2 to 5 `{id?, label, consequence?}`. Required for `choice`. `yes_no` defaults to Sim/Não. |
| `recommended` | The id of the recommended option, or its position (1..n). |
| `urgency` | `now`, `today`, `week` or `whenever` (`agora`, `hoje`, `semana`, `quando_der`). `now` needs a `deadline` within 24 hours or a `blocked` value. At most 3 open `now` cards per owner. |
| `effort` | `quick`, `medium` or `long` (`rapido`, `medio`, `longo`): the effort of answering. |
| `deadline` | ISO 8601 date-time with a time zone. An overdue deadline changes nothing: the card is only marked overdue. |
| `blocked` | What is blocked until the card is answered. |
| `authorizes` | What the answer authorizes, and nothing beyond it. |
| `link` / `artifact_id` / `read_minutes` | What to read. `read` cards need a `link` or an `artifact_id`. |
| `front`, `agent`, `project_id`, `origin_ref` | Labels and the source of the question, for example `task:12`, `session:<id>` or the connector's own reference. |
| `dedupe_key` | An open card of the same owner with the same key is returned instead of a new one. A new urgency, deadline, context or blocked value is applied to it. A key whose card the person deleted (`declined`) is refused with `decision_declined`: the same question is not asked again on its own. |
| `allow_custom_answer` | Default `true`: on every kind (`yes_no` and `choice` included) the person may answer in their own words instead of an option; that answer has `text` and no `option_id`. Send `false` only for a strict choice; an `open` card always takes text. |

Cards are numbered `D-1`, `D-2`, ... by OpenPoet. A number used by another
system belongs in `origin_ref`.

## Order and the desk

The queue is ordered by urgency, then deadline (cards without one last), then
effort, then arrival. One card is on the desk at a time. A new `now` card
takes the desk unless the card already there is also `now`, and the card it
replaces goes back to the queue. A snoozed card returns to the queue when its
time comes.

Before `decisions.next` or `decisions.open` puts a card on the desk, every
open card of a session is checked again. A card whose session is no longer
open (`the session that asked is no longer open`), or an artifact card whose
questions no longer wait (`no question of the artifact waits for an answer any
more`), is cancelled with that reason and never shown.

**Skip** puts the card at the back of the deck and shows the next one. It is
not a snooze and has no time: skipped cards come after every card not yet
seen in this round, and when only skipped cards are left the round closes
and they come back in their usual order. An urgent card (urgency `now`, or a
deadline within 24 hours) skipped comes back after the next 3 cards. The
person returns to a skipped card with Undo, with "‹" (the previous card), or
from the `skipped` list.

**Decks** are filters on the one queue, so a card can be in several:
`all`, `urgent` (urgency `now` or a deadline within 24 hours), `quick`
(effort `quick`), `important` (starred by the person), `front:<name>` (one
per front), and two lists: `waiting` (cards waiting for context) and
`skipped`. `decisions.desk` returns each deck with its count, and
`decisions.next` and `decisions.list` take `deck`.

## Automation capabilities

Discover them with `GET /api/automation/v1/capabilities`. Each capability
describes its payload, and `POST /commands` executes it. The owner of a card
is always the calling client. `agent` only labels which of the client's
agents asked.

| Capability | Scope | Purpose |
|---|---|---|
| `decisions.create` | `decisions:write` | Create a card, or return the open card with the same `dedupe_key`. |
| `decisions.update` | `decisions:write` | Change the urgency, deadline, context, blocked value, link or artifact of one of the client's own cards, and answer a context request (`received`, `context_reply`, `hold`). |
| `decisions.cancel` | `decisions:write` | Cancel one of the client's own cards. A reason is required. |
| `decisions.get` | `decisions:read` | One card with its answers. |
| `decisions.list` | `decisions:read` | The client's open cards. `all_owners: true` lists every owner's cards, for supervision. |
| `decisions.desk` | `decisions:read` | The card on the desk and the queue counts. |
| `decisions.next` | `decisions:answer` | Put the next card on the desk, from a `deck` (`effort: "quick"` still works for quick cards). |
| `decisions.open` | `decisions:answer` | Put a given card (`D-N`) on the desk. |
| `decisions.snooze` | `decisions:answer` | Snooze a card. The default is 4 hours and the maximum is 30 days. |
| `decisions.answer` | `decisions:answer` | Answer once with an option, free text, or both. `from_audio` marks transcribed text; only the transcript is stored. |
| `decisions.complement` | `decisions:answer` | Add to an answer within 10 minutes. |
| `decisions.request_context` | `decisions:answer` | Ask the card's owner for more context instead of answering. The card leaves the queue until the owner updates it. |
| `decisions.skip` | `decisions:answer` | Put the card at the back of the deck and show the next one. |
| `decisions.mark` | `decisions:answer` | Star a card (`important: true`) or clear the star. |

Write capabilities need a `correlation_id` that is a canonical audit
reference, as every policy-gated command does. To make an import or a retry
safe to repeat, send both an `idempotency_key` (the same command is replayed,
not executed again) and a `dedupe_key` (the same open card is returned).

## Events

Every change appends an event to the outbox: `decision.created`, `.updated`,
`.presented`, `.snoozed`, `.answered`, `.complemented`, `.cancelled`, `.declined`,
`.context_requested`, `.context_received`, `.context_returned` and
`.skipped`. The
payload carries `card_id`, `ref`, `owner {type, id, agent}`, `question`,
`urgency`, `effort`, `status`, `origin_ref`, `dedupe_key`, `source`,
`version` and `project_id` when the card has one. `decision.answered` adds
`answer {kind, option_id, option_label, text, from_audio, channel,
answered_by, created_at}`, `authorizes` and `context`. A context request
is never a `decision.answered`: a connector that only follows
`decision.answered` sees nothing new, and the card it asked stays open.

`decision.declined` means the person deleted the card from the queue without
answering ("Excluir card", in the app or the web), on a card of any owner. It
adds `status: "declined"`, `reason` ("excluído pelo usuário no app" or "na
web"), `channel`, `message` ("Card excluído pelo usuário: ele optou por não
responder."), `authorizes_nothing: true` and `ask_again: false`. It is not an
answer, not a cancellation by the owner, and authorizes nothing; the owner
goes on without it and does not ask the same question again on its own. The
card stays in the table (`status` `cancelled` with `declined` = 1) and is read
and listed as `declined` (`?status=declined`); `cancelled` lists only the
cards their owner withdrew. Only the person declines
(`POST /api/decisions/{ref}/decline {version?}`); an owner withdraws its own
card with `decisions.cancel`.

A connector follows only its decisions with the event type prefix filter:

```
GET /api/automation/v1/events?consumer=decisions&filter=decision.
GET /api/automation/v1/events/await?consumer=decisions&filter=decision.&timeout=30
GET /api/automation/v1/events/stream?consumer=decisions&filter=decision.
```

The cursor advances past the events the filter skips. The connector keeps
only the events whose `owner.id` is its own client id, and acknowledges with
`POST /events/ack`. A client limited by a `project_filter` does not receive
decisions about other projects.

## Context requests

When the person cannot decide because something is missing (a link, a
number, an explanation), they ask the card's owner for it instead of
answering. Only cards owned by an agent or a connector can be asked; a
session's own question card can be asked when the question takes text.

**1. The request.** The card becomes `snoozed`, waiting for context, and
leaves the queue (it is listed in the `waiting` deck). OpenPoet appends
`decision.context_requested` with the common payload plus:

```json
{
  "request": {
    "text": "Send me the link to the billing console",
    "from_audio": false,
    "channel": "web",
    "requested_by": "user:local-ui",
    "requested_at": "2026-12-10T14:00:00Z"
  },
  "request_count": 1,
  "return_by": "2026-12-10T14:30:00Z",
  "kind": "choice",
  "front": "infra",
  "context": "…",
  "link": "",
  "artifact_id": "",
  "options": [{"id": "1", "label": "…", "consequence": "…"}],
  "recommended": "1",
  "authorizes": "…"
}
```

A session-owned card gets the request typed into the session as one line
that says it is not an answer. A card from the session's own pending
question answers that question with the request, so the agent can reply and
ask again: the new question reuses the same `D-N`.

**2. Acknowledge (optional).** `decisions.update` with `received: true`
appends `decision.context_received` and gives the owner 24 hours instead of
30 minutes.

**3. Bring the context.** `decisions.update` that changes `context`, `link`
or `artifact_id`, or sets `context_reply` (up to 700 characters, shown on
the card as the owner's reply), returns the card to the queue with the
priority it had and appends `decision.context_returned` with `reason:
"updated"`, `changed_fields`, `context_reply`, `context`, `link` and
`artifact_id`. Send `hold: true` to update the card without returning it
yet. Example:

```json
{"command_id": "…", "capability": "decisions.update", "correlation_id": "…",
 "payload": {"ref": "D-98", "link": "https://console.example.com/billing",
             "context_reply": "Here is the console. Create the account and tell me its id."}}
```

**4. No answer.** If the owner does nothing, the card comes back by itself
when `return_by` passes: after 30 minutes (`reason: "not_received"`) or, if
the request was acknowledged, after 24 hours (`reason: "timeout"`). The card
says so to the person.

The card is then answered as usual and its `decision.answered` is unchanged.


## Every decision for the person is a card

Anything an agent session needs from the account owner (approving a plan,
choosing between options, an OK to deploy, a doubt) reaches them as a card.
The chat only informs. Sessions are told so in the managed instruction block
(`docs-steering`, written to every backend's instruction file), and OpenPoet
makes the cards itself where it can see the question:

| Where the question is | What OpenPoet does | Setting |
|---|---|---|
| The agent asks with the MCP tool `ask_decision` | The session's card, as asked. | — |
| `AskUserQuestion` or a plan approval (ExitPlanMode) | A card at once: the question, or the title of the plan with the plan itself in the context. Several questions or a multi-select become one open card that lists them with their options; its text answers them all. | `decisions_session_prompts` |
| A routine prompt: a tool or command permission (any backend, Claude Code hooks, codex and ACP approvals included), workspace trust, bypass-permissions, a y/n confirmation, any other terminal menu, or a kind OpenPoet does not know | Never a card, however long it waits. The operator that drives the session answers it: it gets `platform.session.awaiting_input` and answers with `sessions.answer_prompt`. `sessions.escalate_prompt` refuses it (`session_question_not_a_card`), and no card can answer it (a card's text never reaches a tool as a deny reason). In a session an automation client created (`spawned_by` `automation_client:…`) a tool permission sends no push to the person either, neither for the permission request nor for Claude Code's own "needs your permission" notification. | — |
| An artifact the session publishes with declared questions (`openpoet-questions`) | ONE card per artifact (`dedupe_key` `artifact:<id>`, `origin_ref` `artifact:<id>@v<version>`, `artifact_id` set), in Portuguese: the question is the first pending question and how many more wait ("Ship it today? (e mais 1 decisão)"); the context has its recommended option, each of the other pending questions as an item with its own, and the artifact's summary (whole, or its first whole sentences up to 600 characters). The artifact's name is only in the card's origin. Options: `artifact` "Vou responder no Artifact" (nothing is recorded; the card does not come back unless a question appears that the version it was made for did not declare) and `recommended` "Seguir com as recomendações" (the recommended card answer: the recommended option of every pending choice is recorded in the artifact as the person's answer, and the session's message lists them). When only free-text questions wait, the second option is `proceed` "Seguir sem essas respostas". The person's own text (`allow_custom_answer`, default) records nothing and reaches the session. A new question, an answer in the artifact or a new version rewrites the open card in place (same number; `decision.updated` with `question`, `options`, `recommended`, `origin_ref`); when nothing waits, the card is cancelled. A declined card keeps out the questions it had, for good; a question it did not have makes a new card with only the new ones. A cancelled card blocks nothing. Every open `single`/`multi` question must declare `recommended` (an option id, or a list for `multi`), or the publish is refused; `deferred`/`decided` and `text` questions are exempt. Legacy cards (one per question, `artifact:<id>:<question id>`) are merged into the artifact's card at start-up and before the desk shows one. At start-up the open cards are also rewritten with the current texts, except those of a closed session or with a context request. Free-text questions count only when the page has no choice. The card belongs to the session that published the current version or, when it is closed, to the last one before it that is open; when none is, no card is made and an open one is cancelled. A version published before this rule (setting `decisions_artifact_cards_since`, written by migration 104) gets no new card. | `decisions_artifact_questions` |
| An artifact that leaves decisions as text, with fewer declared questions than decisions | Refused: `undeclared_decisions`, on every write path, with the decisions that lack a question (see [Artifacts](../artifacts.md#questions-and-answers)). A section that only looks like decisions is published, and the result carries `undeclared_decisions` as a warning. | — |
| A turn that ends asking the person something in the chat, with no card in that turn | `observe` (default): logged only. `enforce`: an open card (`dedupe_key` `turn:<session>`) when nobody answered within the grace period; a new prompt in the session cancels it. Only the last paragraph counts, code and quotes are ignored, and a message that names a card (D-N) is not a question. | `decisions_turn_questions` (`observe`, `enforce`, `off`); grace period `decisions_prompt_grace_seconds` (default 60) |

Every setting also takes a per-project form, `<setting>:<project id>`, and
`off` turns a source off. The decision tools are always allowed in a session,
whatever the tool policy says, so every session can ask.

Agent sessions use the MCP tools `ask_decision`, `list_decisions`,
`get_decision`, `update_decision` and `cancel_decision`. When a card owned by
a session is answered, OpenPoet types one line with the answer into the
session. Answering a card made from the session's pending question answers
that question in the session. A declined card is typed in the same way, as
`[OpenPoet decision D-N declined] Card excluído pelo usuário: ele optou por
não responder.`, and a declined card made from the session's pending question
answers that question with the same words. A session's pending question that
takes no text (a plain menu) becomes a strict choice (`allow_custom_answer`
false).

The operator can send the owner's own pending decision (`ask_user_question`
or `plan_approval`) to the queue at once, with another urgency; any other
kind is refused:

```json
{"command_id": "…", "idempotency_key": "…", "capability": "sessions.escalate_prompt",
 "target": {"id": "<session id>"}, "payload": {"question_id": "h_…", "urgency": "now"}}
```

## Notifications

A card created with urgency `now`, or raised to it, creates a notification
that links to the card, with a web push. Pushes are at least two minutes
apart. Inside that window the notification is still stored and shown in the
app, without a push.

## The DeciQueue app (contract v1)

OpenPoet is a client of the DeciQueue Android app. The app owns the contract
(`spec/deciqueue-v1.md` in github.com/miqueiasdernier/deciqueue); OpenPoet
adapts to it (`internal/deciqueue`, `internal/handlers/deciqueue_client.go`).

- Connecting: in the app, New connection shows a link
  (`https://<relay>/c/<mailbox>#k=<key>&p=<pairing>`). The signed-in owner
  pastes it in Settings › DeciQueue App (`POST /api/deciqueue/connections`);
  OpenPoet claims the relay mailbox and says `hello`, and the person accepts
  it in the app. One link per client; it works once, for 10 minutes.
- Storage: `deciqueue_connections` (the key and the relay token encrypted
  with the credentials key) and `deciqueue_sent` (the card versions already
  sent). The relay sees only encrypted messages.
- Sync: every connection sends each card and its changes (`card`,
  `card_gone`) and the queue, and applies the app's actions through the
  decision service with channel `app`. `decline` ("Excluir card") closes the
  card as `declined` and sends `card_gone` with reason `declined: …`; every
  card carries `custom_answer` (OpenPoet's `allow_custom_answer`). Actions carry an `op_id`; the
  `dq_ops` ledger returns the first result to a retry instead of acting twice.
- Artifacts: a card about an artifact carries a `protected` link. The app
  asks for it with `open_link` and gets `/o/<ticket>`: the artifact,
  read-only, once, within 5 minutes, with the artifact sandbox headers and no
  session. It needs the public base URL. Other OpenPoet pages are sent as
  plain links (they open in a browser paired with OpenPoet).
- Disconnecting: `DELETE /api/deciqueue/connections/{id}` deletes the
  mailbox; the app does the same from its side, and OpenPoet ends the
  connection when the mailbox is gone.
- The earlier `dq/1` surface (`/dq/1/*`, `/.well-known/decision-queue`,
  `/d/{ref}`, pairing by code) is retired. Its tables stay, unused.
