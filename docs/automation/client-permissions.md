# Permissions of automation clients

A client of the automation API can do what its scopes allow. The scopes are
given when the client is created (`openpoet-automation-client`) and changed
afterwards in **Settings > Automation Clients**, or with the API below.

A change applies to the client's next request. The token stays the same and
OpenPoet is not restarted. A request that was already waiting (`/events/stream`,
`/events/await`, `/sessions/{id}/wait`) delivers nothing more once its scope is
removed. A command refused with `insufficient_scope` never ran, so the same
envelope, with the same idempotency key, runs once the scope is granted.

## API

Only the person signed in to OpenPoet (the web app or a paired device) can use
these routes, reads included. An automation token or a session token gets 403.
No answer carries any part of a client's token.

| Route | What it does |
| --- | --- |
| `GET /api/config/automation-clients` | `{clients, scopes}`: the clients with their scopes, and every scope that exists, with its description |
| `GET /api/config/automation-clients/{id}` | `{client, changes}`: one client and the latest 20 changes to its scopes |
| `PUT /api/config/automation-clients/{id}/scopes` | Replaces the scopes and returns the same as the `GET` of the client |

```json
{"scopes": ["events:read", "tasks:read"], "expected_scopes": ["tasks:read"]}
```

`expected_scopes` are the scopes the change starts from. If the client has other
scopes by then, nothing is written and the answer is 409: read the client again
and redo the change. A scope that does not exist is refused with 400.

## Record

Each change adds a row to `automation_client_scope_changes`: who (web app or
paired device), when, and the scopes before and after. The rows stay when the
client is deleted.

## Adding a scope

Describe it in `internal/automation/scope_catalog.go`. A scope without an entry
there cannot be granted.
