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

## Automation capabilities

Discover them with `GET /api/automation/v1/capabilities`. Each capability
describes its payload, and `POST /commands` executes it. The owner of a card
is always the calling client. `agent` only labels which of the client's
agents asked.

| Capability | Scope | Purpose |
|---|---|---|
| `decisions.create` | `decisions:write` | Create a card, or return the open card with the same `dedupe_key`. |
| `decisions.update` | `decisions:write` | Change the urgency, deadline, context or blocked value of one of the client's own cards. |
| `decisions.cancel` | `decisions:write` | Cancel one of the client's own cards. A reason is required. |
| `decisions.get` | `decisions:read` | One card with its answers. |
| `decisions.list` | `decisions:read` | The client's open cards. `all_owners: true` lists every owner's cards, for supervision. |
| `decisions.desk` | `decisions:read` | The card on the desk and the queue counts. |
| `decisions.next` | `decisions:answer` | Put the next card on the desk (`effort: "quick"` for quick cards only). |
| `decisions.open` | `decisions:answer` | Put a given card (`D-N`) on the desk. |
| `decisions.snooze` | `decisions:answer` | Snooze a card. The default is 4 hours and the maximum is 30 days. |
| `decisions.answer` | `decisions:answer` | Answer once with an option, free text, or both. `from_audio` marks transcribed text; only the transcript is stored. |
| `decisions.complement` | `decisions:answer` | Add to an answer within 10 minutes. |

Write capabilities need a `correlation_id` that is a canonical audit
reference, as every policy-gated command does. To make an import or a retry
safe to repeat, send both an `idempotency_key` (the same command is replayed,
not executed again) and a `dedupe_key` (the same open card is returned).

## Events

Every change appends an event to the outbox: `decision.created`, `.updated`,
`.presented`, `.snoozed`, `.answered`, `.complemented` and `.cancelled`. The
payload carries `card_id`, `ref`, `owner {type, id, agent}`, `question`,
`urgency`, `effort`, `status`, `origin_ref`, `dedupe_key`, `source`,
`version` and `project_id` when the card has one. `decision.answered` adds
`answer {kind, option_id, option_label, text, from_audio, channel,
answered_by, created_at}`, `authorizes` and `context`.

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

## Sessions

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
