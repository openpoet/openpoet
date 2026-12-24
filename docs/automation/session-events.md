# Session events

Events that tell an automation client what a session is doing: that it stopped
to wait for someone, that the wait is over, and how each run ended. They are
read like any other event (scope `events:read`):

```
GET /api/automation/v1/events?consumer=sessions&filter=session.
GET /api/automation/v1/events/await?consumer=sessions&filter=session.&timeout=30
GET /api/automation/v1/events/stream?consumer=sessions&filter=session.
```

In every event below `aggregate` is `{type: "session", id: <session id>}` and
the payload has `session_id` and `project_id` (`0` when the project could not
be read), so a client's `project_filter` applies. `last_input`, when present,
says who wrote the last prompt the agent accepted. New fields and new values
may be added: ignore a field and tolerate a value you do not know.

## Typed events

### `session.needs_input`

The session stopped on a question. It is published once per question, within
about a second.

| Field | Meaning |
|---|---|
| `question_id` | The question. The same id `sessions.get` shows in `awaiting_input` and `sessions.answer_prompt` takes |
| `kind` | `question` (it wants an answer) or `approval` (it wants a yes to something it is about to do) |
| `prompt_kind` | The detailed kind. `approval`: `tool_permission`, `plan_approval`, `workspace_trust`, `bypass_permissions`. `question`: `ask_user_question`, `confirm`, `selection` |
| `source` | `hook` (parked in OpenPoet) or `terminal` (a dialog on the agent's screen) |
| `tool_name` | The tool that asks, when there is one |
| `excerpt` | The start of the question, on one line, with secrets masked. The options are in `sessions.get` |
| `detected_at` | When OpenPoet first saw it |
| `last_input` | Optional |

An unknown `prompt_kind` is a `question` unless one of its options grants a
permission.

### `session.input_resolved`

That question is no longer pending, whatever the channel. Every `needs_input`
gets one, with the same `question_id`, `kind`, `prompt_kind`, `source`,
`tool_name` and `detected_at`, plus:

| Field | Meaning |
|---|---|
| `resolution` | See below |
| `resolved_by` | Who answered (`user:…`, `automation_client:…`), when OpenPoet delivered the answer |

| `resolution` | Meaning |
|---|---|
| `answered` | OpenPoet delivered an answer: web, phone, decision card or `sessions.answer_prompt` |
| `outside` | It went away without OpenPoet carrying an answer: answered in the terminal, or withdrawn by the agent (its turn was interrupted) |
| `dismissed` | Closed in OpenPoet and handed back to the agent's own terminal dialog, which is announced as a new question |
| `timeout` | Nobody answered in time (590 s); the agent was told deny |
| `session_ended` | The session ended with it open |
| `server_restart` | OpenPoet restarted with it open. If the session is still waiting once restored, a new `needs_input` follows |

It says the question is over, not what the answer was. A question answered
within the same second it appeared may produce neither event.

### `session.run_settled`

A run (one turn of the agent, from the prompt it accepted until it is back at
its prompt) ended.

| Field | Meaning |
|---|---|
| `outcome` | `completed`, `failed`, `interrupted` or `cancelled` |
| `basis` | How OpenPoet knows: `agent`, `transcript`, `process` or `inferred` |
| `reason` | The signal behind it, for diagnosis (`Stop`, `screen`, `session_stopped`, …) |
| `started_at` | When the run started; omitted when the start was not seen |
| `turn_id` | The agent's own turn id (Codex, Antigravity) |
| `last_input` | Optional |

| `outcome` | Meaning |
|---|---|
| `completed` | The agent finished its turn. It does not say the task is done |
| `failed` | The turn ended in an error, or the agent process died in the middle of it |
| `interrupted` | The turn was cut short and the session goes on: an Esc, a server restart, a dropped remote connection. Also an agent process that exited normally in the middle of a turn |
| `cancelled` | The session was stopped with the turn open |

| `basis` | Meaning |
|---|---|
| `agent` | The agent reported the end of its turn |
| `transcript` | The agent's transcript shows how the turn ended |
| `process` | The agent process or the OpenPoet server stopped |
| `inferred` | The agent is back at a prompt and nothing says how the turn ended. Reported as `interrupted` |

Things to know:

- Claude Code sends no hook when a turn is interrupted with Esc or dies on a
  failed API request. OpenPoet notices it on the agent's screen and confirms
  it in the transcript, usually within seconds and at most about a minute
  later. If the screen gave no sign, the next prompt settles it.
- A Stop that never reaches OpenPoet leaves its run without an event when the
  next prompt arrives before the agent reports being idle.
- An Esc pressed before the agent wrote anything leaves no trace in the
  transcript. That run joins the next one.
- A prompt typed while the agent works joins the run: one event for both.
- Every `session.turn_completed` has its `run_settled`, except the one Copilot
  sends when its session ends between turns. The reverse is not true: most
  interrupted and cancelled runs have no `turn_completed`.
- The event does not change the turn state that guards `sessions.send_input`.
  After an Esc the turn may still read as open: see `sessions.turn_preflight`.
- A restart settles the runs it cut as `interrupted`. The prompt OpenPoet
  types to resume the session starts a new run.

## Events that existed before

They are unchanged and keep being published. A consumer can move to the typed
events one at a time; while it follows both, it sees each fact twice.

| Event | Typed counterpart |
|---|---|
| `session.awaiting_input` (`kind`, `excerpt`): a question seen in the terminal output, or an approval of a Codex session | `session.needs_input` |
| `platform.session.awaiting_input`: any question, with no detail | `session.needs_input` |
| `platform.session.input_resolved`: the session is waiting on nothing | `session.input_resolved`, one per question |
| `session.turn_completed` (`files_touched`, `last_message`, `report_ref`): the agent sent a Stop, whatever the outcome | `session.run_settled` |

`GET /sessions/{id}/wait` still settles only on `session.turn_completed`,
`session.awaiting_input` and the end of the session.

## What a consumer has to accept

An adapter that rejects event types or fields it does not know must accept:

- the event types `session.needs_input`, `session.input_resolved` and
  `session.run_settled`, `schema_version` 1;
- in the first two: `question_id`, `kind`, `prompt_kind`, `source`,
  `tool_name`, `detected_at`; in `needs_input` also `excerpt` and
  `last_input`; in `input_resolved` also `resolution` and `resolved_by`;
- in `run_settled`: `outcome`, `basis`, `reason`, `started_at`, `turn_id` and
  `last_input`.

`tool_name`, `detected_at`, `resolved_by`, `started_at`, `turn_id` and
`last_input` may be absent. To stop insisting on something already answered,
match `input_resolved` to `needs_input` by session and `question_id`.
