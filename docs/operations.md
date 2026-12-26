# The operations

Every operation takes one JSON object and returns one, whichever way you call it.

There are 26 operations, named `noun_verb`:

| Group | Operations |
|---|---|
| context | `context_get` |
| memory | `memory_add` `memory_search` `memory_get` `memory_update` `memory_delete` |
| state | `state_put` `state_get` `state_list` `state_delete` `state_history` |
| event | `event_append` `event_list` `event_get` |
| entity | `entity_resolve` `entity_get` `entity_list` `entity_update` `entity_merge` |
| namespace | `namespace_list` `namespace_stats` `namespace_reembed` `namespace_compact` `namespace_delete` |
| log | `log_read` `log_purge` |

The full reference is [`docs/api.md`](api.md). It is generated from the
code, as are the JSON Schemas at `GET /v1/operations`, the OpenAPI document at
`GET /v1/openapi.json`, the MCP tool list and the CLI's flags, so they cannot
disagree with each other.

The API is built to be predictable, for people and for models:

- **Everything is a `POST` with a JSON object.** No path parameters, no verbs to guess.
- **Strict input.** An unknown field is an error that names the field you probably meant, not a silent no-op.
- **One error shape.** `{"error": {"code", "message", "details"}}`, with a small fixed set of codes. The message says how to fix the call.
- **Namespaces isolate.** Every operation takes `namespace` (default `default`): one per agent, user, project or tenant.
- **Nothing is lost quietly.** Updates and deletes are new entries in an append-only log; the past stays readable with `as_of`, as far back as the server keeps history (all of it, unless retention is set).
