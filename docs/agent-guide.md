# Using Holdfast from an AI agent

This guide has two readers:

- someone **giving an agent memory**: connecting a coding agent or an agent
  runtime to Holdfast (parts 1 to 3);
- an **AI coding agent integrating Holdfast** into an application: the rules
  that make the API safe to use without trial and error (parts 4 and 5).

For working on Holdfast's own code, see [`AGENTS.md`](../AGENTS.md).

## 1. Connect

Holdfast serves the Model Context Protocol at `/mcp` on the same port as its
HTTP API. With the server running (`docker compose up -d`):

**Clients that speak HTTP** (Claude Code, and most current clients) need only the URL:

```bash
claude mcp add --transport http holdfast http://localhost:4653/mcp
```

**Clients that launch a command** use the binary as a relay to the server.
Any number of clients can share one server this way:

```json
{
  "mcpServers": {
    "holdfast": {
      "command": "/path/to/holdfast",
      "args": ["mcp", "--url", "http://localhost:4653"]
    }
  }
}
```

**No server at all**: `holdfast mcp --data /absolute/path/to/data` opens a
data directory directly. This is the least setup, but only one process can
have a directory open, so it suits a single client.

Options, as query parameters on the URL or flags on `holdfast mcp`:

| | URL | Flag |
|---|---|---|
| Give this connection its own namespace | `?namespace=my-project` | `--namespace my-project` |
| Offer this connection fewer tools | `?tools=core` | `--tools core` |

Which tools an agent can get at all is the server's decision, not the
client's: `HOLDFAST_MCP_TOOLS` (`core` unless changed) is the most any
connection is offered. `?tools=` can narrow that for one connection; asking
for more is refused with an explanation. With `holdfast mcp --data` there is
no server, so `--tools` there sets the tool set directly.

If the server requires API keys, HTTP clients send
`Authorization: Bearer <key>`, and `holdfast mcp --url` reads the key from
`HOLDFAST_API_KEY`. More configurations are in [`examples/mcp.md`](../examples/mcp.md).

**Namespaces are how you scope memory.** One namespace per project keeps a
coding agent's knowledge of different codebases apart; one per end user keeps
customers apart; one per agent keeps a fleet's scratch state apart. A
connection without a namespace uses the server's default.

## 2. What the agent gets

By default the agent is offered twelve tools, the *core* set:

| Tool | Use |
|---|---|
| `context_get` | Load relevant memories, recent events and current state in one call |
| `memory_add` `memory_search` `memory_update` `memory_delete` | Long-term recall |
| `state_put` `state_get` `state_list` `state_delete` | Things with a current value |
| `event_append` `event_list` | The record of what happened |
| `entity_resolve` | A canonical ID for a person, project or thing |

A server run with `HOLDFAST_MCP_TOOLS=all` also offers the less common
operations (history, fetching by ID, entity management, namespace statistics).
`admin` adds the operator-level ones: re-embedding, compacting and deleting a
namespace, and reading the raw log.

On connecting, the server also gives the agent short instructions on how to
use these well. They amount to the loop below.

## 3. The loop that works

```
when a task starts      context_get(query = what you are about to do)
while working           event_append for tool calls and actions worth a trail
                        state_put / state_get for plans, progress, checkpoints
when you learn something worth keeping
                        memory_add(one self-contained statement, with its entities)
when a memory is wrong  memory_update or memory_delete, never a contradicting memory_add
when a task ends        memory_add a summary of what was done and decided
```

Some clients do not show server instructions to the model. If your agent is
not using its memory, put this in its system prompt, or in the instruction
file your coding agent reads (`CLAUDE.md`, `AGENTS.md`):

```text
You have durable memory through the holdfast tools. It persists across conversations.
- At the start of every task, call context_get with a query describing the task.
- When you learn a lasting fact, preference, decision (with its reason) or lesson,
  call memory_add with one self-contained sentence and the entities it concerns.
- If a stored memory is wrong or outdated, fix it with memory_update or memory_delete.
- Keep plans and progress in state_put (pass the version you read as if_version).
- Record significant actions and their outcomes with event_append.
```

### What goes where

| Kind of information | Store it as | Example |
|---|---|---|
| Something true to recall later | **memory** | "The staging database is pg-stage-2." |
| A preference or a decision and its reason | **memory** with `kind` | "Deploys need a second approval since the March incident." |
| Something with a current value that changes | **state** | A task list, a plan, progress through a migration |
| Something that happened at a moment | **event** | A tool call and its result, a message, an error |
| A person, project, service, customer | **entity**, linked from the above | `{"type": "person", "name": "Ada"}` |

Rules of thumb:

- A memory is **one statement that stands on its own**. "She prefers the second
  option" is useless next month; "Ada prefers Go over TypeScript for services" is not.
- **Events are facts about the past and never change. Memories are conclusions
  and do.** Log the tool call as an event; remember what it taught you as a memory.
- Reach for **state** when you would otherwise search for "the latest" of
  something. State is read by key, exactly, with no ranking involved.
- **Link entities** by passing `entities: [{"type": "...", "name": "..."}]`.
  They are created on first mention and matched afterwards by name or alias,
  ignoring case and punctuation, so there is no need to resolve them first.
  A different spelling ("Ada L." for "Ada Lovelace") is a different entity
  until you add it as an alias (`entity_update`) or merge the two
  (`entity_merge`); `entity_resolve` lists such lookalikes as `candidates`.

## 4. Rules of the API, for agents writing code against it

Everything below holds for every operation, over HTTP, MCP and the CLI alike.

**Shape.** `POST /v1/<operation>` with a JSON object; the answer is a JSON
object. There are no path parameters and no other verbs. An empty body means
no arguments. In the answer, a single record sits under a key named for what
it is (`memory`, `document`, `event`, `entity`) and a list under the plural,
so `memory_add` answers `{"memory": {"id": ...}}` and `state_get` answers
`{"document": {"value": ..., "version": ...}}`.

**Client libraries.** In Python and TypeScript, use the typed clients in
[`sdk/`](../sdk): one method per operation, generated from the same registry
as the server, so a result read at the wrong level (`result["id"]` instead of
`result.memory.id`) is a type error instead of a bug. They also do the
compare-and-swap loop described under *Concurrency* below
(`update_state` / `updateState`) and raise one error type carrying `code`,
`message` and `details`. From Go, use package [`client`](../client/client.go).

**Discovery.** Do not guess field names. `GET /v1/operations` returns every
operation with JSON Schemas for its input and output; `GET /v1/openapi.json`
is the same as OpenAPI 3.1; [`docs/api.md`](api.md) is the same for reading.
The schemas are generated from the server's own types.

**Strictness.** Unknown fields are rejected, with the likely intended name in
the message. Required fields are exactly those listed as `required` in the
schema. Nothing is silently ignored.

**Errors.** A failed call returns a non-2xx status and
`{"error": {"code": "...", "message": "...", "details": {...}}}`. Branch on
`code`; show `message` to the model or the user, it says how to fix the call.

| Code | HTTP | What to do |
|---|---|---|
| `invalid_argument` | 400 | Fix the request. Retrying unchanged will fail again. |
| `not_found` | 404 | The ID or key does not exist. |
| `already_exists` | 409 | A record with that ID exists. On a retry with your own ID, treat as success. |
| `version_conflict` | 409 | Someone else wrote first. Read again (`details.current_version`) and retry. |
| `failed_precondition` | 400 | The server is not in a state to do this (an embedder mismatch, a damaged log); the message says what to do. |
| `unknown_operation` | 404 | No such operation; the message suggests the nearest name. |
| `payload_too_large` | 413 | A value exceeds a size limit. |
| `unauthenticated` | 401 | Missing or wrong API key. |
| `permission_denied` | 403 | Not allowed, including requests from a web origin that is not allow-listed. |
| `unavailable` | 503 | Temporary (for example the embedding service is down). Retry with backoff. |
| `internal` | 500 | A bug in Holdfast. Please report it. |

Over MCP, a failed tool call returns the same `{"error": ...}` object as the
tool's text, with `isError` set.

**Namespaces.** Every data operation accepts `namespace`; omit it for the
default. Over HTTP, `?namespace=` on the URL sets it for requests whose body
does not. Names are up to 128 lower-case letters, digits, `.`, `_` and `-`,
starting with a letter or digit and not ending with a dot. A namespace exists
from its first successful write; there is nothing to create beforehand.

**Retries.** Writes are not automatically idempotent, so make them so:

- `memory_add` and `event_append` accept an `id` of your choosing. Retrying
  with the same `id` fails with `already_exists` instead of storing a duplicate.
- `state_put` with `if_version` succeeds once: a retry after a success gets
  `version_conflict`, which tells you the write landed.
- `memory_update`, `state_put` without `if_version`, deletes and
  `entity_resolve` are safe to repeat.

**Concurrency.** For read-modify-write on state, read the document, then write
with `if_version` set to the version you read (`0` means "must not exist
yet"). On `version_conflict`, read again and reapply your change. `merge: true`
changes some keys of an object without resending the rest.

**Paging.** List operations return `next_cursor` when there is more; pass it
back as `cursor` unchanged. `log_read` uses `after_seq` and `next_after_seq`
the same way.

**Time.** Timestamps are RFC 3339 in UTC, for example `2026-01-31T09:00:00Z`.
Every read of a namespace's data accepts `as_of` (a timestamp) or `as_of_seq`
(a sequence number from an earlier response) to answer as of that moment
(`namespace_list` and `log_read` do not). Such a read is repeatable: it never
includes a write that lands while it runs. To read several things at one
consistent point, take the `seq` from the first response and pass it as
`as_of_seq` to the rest.

Deleting does not erase the past: a read with `as_of` from before a
`memory_delete` or `state_delete` still returns the deleted value. That is
intended (the history is the record of what happened), and it matters to
operators: anything an agent can read now, it can read later too, unless the
server's retention or an operator's `log_purge` has removed it. A purged item
reads as a stub with `purged: true` and its values gone. See [`SECURITY.md`](../SECURITY.md).

**IDs.** Server-generated IDs are prefixed by kind: `mem_`, `evt_`, `ent_`.
Every record carries `seq`, its position in the namespace's log.

**Search.** `memory_search` returns the nearest memories, ranked; it does not
decide whether the nearest is near enough. Each hit has `score` (ranking only,
comparable within one response), `vector_score` (cosine similarity) and
`text_score` (keyword match). Use `min_similarity`, or your own threshold on
those scores, if weak matches would hurt. Without a query it lists the newest
memories. Filter on metadata with
`{"filter": {"project": "atlas", "priority": {"$gte": 2}}}`.

**Your own vectors.** `memory_add` takes an optional `embedding` to store
instead of having the server embed the text. A namespace holds vectors of one
size from one model, so on a server that has an embedder a vector of another
size is refused (`invalid_argument`, with the size expected). To bring every
vector yourself, run the server with `HOLDFAST_EMBEDDER=none`.

**Limits.** Memory text 64 KiB; state documents and event payloads 1 MiB;
metadata 64 KiB; 64 entity links per record and 64 aliases per entity; JSON
nested at most 100 levels deep; embeddings 16,384 dimensions; filters 128
conditions, 1,000 items per `$in`/`$nin` and 8 levels of `$and`/`$or`/`$not`;
`context_get` 200 `keys`. Page sizes default to 10 (memories) or 50 and are
capped at 100 (memories) or 1,000.

**Numbers.** State values and event payloads are stored exactly as sent.
Memory metadata and entity attributes are decoded so they can be filtered and
merged, which makes their numbers 64-bit floats: an integer above 2^53 loses
precision there. Put identifiers like that in a string.

## 5. Turning operations into tool definitions

If your agent framework wants function or tool definitions rather than MCP,
build them from `/v1/operations`: each entry's `name`, `summary` plus
`description`, and `input_schema` are exactly a tool definition, and calling
the tool is `POST /v1/<name>` with the arguments the model produced.

```python
import json, urllib.error, urllib.request

BASE = "http://localhost:4653"

def tools(core_only=True):
    ops = json.load(urllib.request.urlopen(f"{BASE}/v1/operations"))["operations"]
    return [
        {
            "name": op["name"],
            "description": (op["summary"] + " " + op.get("description", "")).strip(),
            "input_schema": op["input_schema"],   # "parameters" in some APIs
        }
        for op in ops
        if op["core"] or not core_only
    ]

def call(name, arguments):
    req = urllib.request.Request(
        f"{BASE}/v1/{name}", data=json.dumps(arguments).encode(),
        headers={"Content-Type": "application/json"})
    try:
        return json.load(urllib.request.urlopen(req))
    except urllib.error.HTTPError as e:
        return json.load(e)   # {"error": {...}}: hand it back to the model
```

Hand failed calls back to the model as they are. The error messages are
written to be acted on.

In Python and TypeScript the typed clients make `call` unnecessary for your
own code: `Holdfast().memory_add(content=...)` in Python,
`new Holdfast().memoryAdd({ content: ... })` in TypeScript. Keep the generic
form above for calls a model chooses at run time; both clients also have an
untyped `call(operation, arguments)` for that.

[`examples/python/agent_memory.py`](../examples/python/agent_memory.py) and
its twin [`examples/typescript/agent_memory.ts`](../examples/typescript/agent_memory.ts)
are complete examples of the loop in part 3 on those clients, and
[`examples/embedded`](../examples/embedded/main.go) shows the engine used as a
Go library with no server.

## Debugging an agent with Holdfast

The reason to keep events, state and memories under one ordering is to be
able to ask what the agent knew when it acted:

- `event_list` with a `session` shows what it did, in order.
- Take the `seq` of an event and pass it as `as_of_seq` to `memory_search`,
  `state_get` or `context_get`: you see the world as the agent saw it at that
  point.
- `log_read` (admin tool set) shows every change with its author.
