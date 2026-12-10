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
| `context` | Self-contained, 40 to 700 characters. Secrets are masked. |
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
| `dedupe_key` | An open card of the same owner with the same key is returned instead of a new one. A new urgency, deadline, context or blocked value is applied to it. |

Cards are numbered `D-1`, `D-2`, ... by OpenPoet. A number used by another
system belongs in `origin_ref`.

## Order and the desk

The queue is ordered by urgency, then deadline (cards without one last), then
effort, then arrival. One card is on the desk at a time. A new `now` card
takes the desk unless the card already there is also `now`, and the card it
replaces goes back to the queue. A snoozed card returns to the queue when its
time comes.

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
`.presented`, `.snoozed`, `.answered`, `.complemented`, `.cancelled`,
`.context_requested`, `.context_received`, `.context_returned` and
`.skipped`. The
payload carries `card_id`, `ref`, `owner {type, id, agent}`, `question`,
`urgency`, `effort`, `status`, `origin_ref`, `dedupe_key`, `source`,
`version` and `project_id` when the card has one. `decision.answered` adds
`answer {kind, option_id, option_label, text, from_audio, channel,
answered_by, created_at}`, `authorizes` and `context`. A context request
is never a `decision.answered`: a connector that only follows
`decision.answered` sees nothing new, and the card it asked stays open.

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


Agent sessions use the MCP tools `ask_decision`, `list_decisions`,
`get_decision`, `update_decision` and `cancel_decision`. When a card owned by
a session is answered, OpenPoet types one line with the answer into the
session. A session's own pending question (a single question with 2 to 5
options, or a free-text one) also becomes a card. Answering that card answers
the question in the session. The `decisions_session_prompts` setting turns
this off globally (`off`), and `decisions_session_prompts:<project id>` turns
it off for one project.

## Notifications

A card created with urgency `now`, or raised to it, creates a notification
that links to the card, with a web push. Pushes are at least two minutes
apart. Inside that window the notification is still stored and shown in the
app, without a push.
