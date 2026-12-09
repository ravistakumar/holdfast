# API reference

<!-- Generated from the operation registry by `holdfast ops --markdown`. Do not edit by hand: run `make docs`. -->

Holdfast has one API with three ways in. Every operation below is

- an HTTP endpoint: `POST /v1/<operation>` with a JSON object as the body,
- an MCP tool named `<operation>` taking the same JSON object as arguments,
- a CLI command: `holdfast <operation> --field value ...`.

Arguments and results are the same JSON in all three. The machine-readable form of this page is served at
`GET /v1/operations` (JSON Schemas) and `GET /v1/openapi.json` (OpenAPI 3.1).

## Conventions

**Namespaces.** Almost every operation takes an optional `namespace`: an isolated space, typically one per agent, user,
project or tenant. Omit it to use the default namespace (`default` unless configured otherwise). Names are 1-128 characters
from `a-z`, `0-9`, `.`, `_` and `-`, starting with a letter or digit and not ending with a dot. A namespace comes into
existence with its first successful write; reading one that has never been written returns empty results, not an error.

**Time travel.** Every operation that reads a namespace's data takes `as_of` (an RFC 3339 time) or `as_of_seq` (a log
sequence number) and then answers as the namespace was at that point, however much is written while it runs. Every
record carries the `seq` of the write that produced it. (`namespace_list` and `log_read` take neither: one is not about
a single namespace, the other is the history itself.)

**Strict arguments.** Unknown fields and wrong types are rejected with an error that lists the valid fields. Limits are
clamped to their documented maximum rather than rejected.

**Results.** Every answer is a JSON object. A single record sits under a key named for what it is (`memory`,
`document`, `event`, `entity`) and a list under the plural, so `state_get` answers `{"document": {...}}` and
`memory_search` answers `{"memories": [...]}`. Each operation's table below lists its fields.

**Paging.** List operations return `next_cursor` when there is more. Pass it back as `cursor`, unchanged, with the same
other arguments.

**Filters.** `filter` arguments use a small MongoDB-style language: `{"field": value}` for equality, dotted paths for
nested fields, and the operators `$eq $ne $gt $gte $lt $lte $in $nin $exists $and $or $not`,
for example `{"status": "open", "priority": {"$gte": 2}}`.

**Errors.** A failed call returns `{"error": {"code", "message", "details"}}`. Branch on `code`; show `message` to a
human or a model. Over MCP the same object is the tool result, with `isError` set.

| Code | HTTP status | Meaning |
|---|---|---|
| `invalid_argument` | 400 | The request is malformed or a value is out of range. Fix the arguments; retrying unchanged will fail again. |
| `not_found` | 404 | The record addressed by ID or key does not exist. |
| `already_exists` | 409 | A record with that ID or name already exists. |
| `version_conflict` | 409 | A compare-and-swap write lost a race: the document changed since it was read. Read it again and retry. |
| `failed_precondition` | 400 | The request is valid but the system is not in a state to serve it, for example vector search on a namespace whose embedder changed. The message says what to do. |
| `unknown_operation` | 404 | No operation has that name. |
| `payload_too_large` | 413 | The request or one of its values exceeds a size limit. |
| `unauthenticated` | 401 | Credentials are missing or wrong. |
| `permission_denied` | 403 | The caller is not allowed to do this. |
| `unavailable` | 503 | A temporary failure, such as an embedding service outage. Retry later. |
| `internal` | 500 | A bug or unexpected condition in Holdfast. |

## Operations

Operations marked *core* are the tools offered to agents over MCP by default. The others are offered when the server
is run with `HOLDFAST_MCP_TOOLS=all`, and those marked *admin*, which are operator-level, only with
`HOLDFAST_MCP_TOOLS=admin`. That setting is a ceiling: a connection can narrow it with `?tools=`, not widen it.
Over HTTP and the CLI every operation is available.

**Context** — One call that assembles what an agent needs to start work.

| Operation | What it does |
|---|---|
| [`context_get`](#context_get) *core* | Load everything relevant to a task in one call: matching memories, recent events and current state. |

**Memory** — Text an agent wants to recall later, searchable by meaning and by keyword.

| Operation | What it does |
|---|---|
| [`memory_add`](#memory_add) *core* | Store a piece of text for later recall. |
| [`memory_search`](#memory_search) *core* | Find memories by meaning and keywords, or list the most recent ones. |
| [`memory_get`](#memory_get) | Fetch one memory by ID. |
| [`memory_update`](#memory_update) *core* | Change a memory's text, kind, metadata, links or source, keeping its ID. |
| [`memory_delete`](#memory_delete) *core* | Delete a memory by ID. |

**State** — Versioned JSON documents read and written by key, with compare-and-swap.

| Operation | What it does |
|---|---|
| [`state_put`](#state_put) *core* | Create or replace a JSON document under a key. |
| [`state_get`](#state_get) *core* | Read the JSON document stored under a key. |
| [`state_list`](#state_list) *core* | List the documents of a collection in key order. |
| [`state_delete`](#state_delete) *core* | Delete the document stored under a key. |
| [`state_history`](#state_history) | List the recent versions of a document, newest first. |

**Event** — The append-only timeline of what happened: messages, tool calls, actions.

| Operation | What it does |
|---|---|
| [`event_append`](#event_append) *core* | Append an event to the timeline: a message, a tool call, an action, an observation, an error. |
| [`event_list`](#event_list) *core* | Read the timeline, newest first by default. |
| [`event_get`](#event_get) | Fetch one event by ID. |

**Entity** — Canonical people, projects and things that memories and events refer to.

| Operation | What it does |
|---|---|
| [`entity_resolve`](#entity_resolve) *core* | Get the canonical entity for a name, creating it if it does not exist. |
| [`entity_get`](#entity_get) | Fetch an entity by ID, or by type and name. |
| [`entity_list`](#entity_list) | List entities, ordered by type and name. |
| [`entity_update`](#entity_update) | Rename an entity, change its aliases, or change its attributes. |
| [`entity_merge`](#entity_merge) | Fold one entity into another when both are the same real-world thing. |

**Namespace** — Isolated spaces, one per agent, user, project or tenant.

| Operation | What it does |
|---|---|
| [`namespace_list`](#namespace_list) | List the namespaces that exist. |
| [`namespace_stats`](#namespace_stats) | Count what a namespace holds and report its latest sequence number. |
| [`namespace_reembed`](#namespace_reembed) *admin* | Rebuild a namespace's vectors with the server's current embedder. |
| [`namespace_compact`](#namespace_compact) *admin* | Snapshot a namespace now and drop the history its retention settings no longer keep. |
| [`namespace_delete`](#namespace_delete) *admin* | Permanently delete a namespace with everything in it, including its history. |

**Log** — The ordered record of every change: audit trail and change feed, and the purge that removes values from it for good.

| Operation | What it does |
|---|---|
| [`log_read`](#log_read) *admin* | Read a namespace's append-only log: every change ever made, in order. |
| [`log_purge`](#log_purge) *admin* | Remove the values of named memories, state documents, events or entities from the whole history, for good. |

### context_get

Load everything relevant to a task in one call: matching memories, recent events and current state. *(core, read-only)*

Call this at the start of a task or conversation, with query set to what you are about to do, before answering from scratch. It returns the most relevant memories, the latest events (oldest first, optionally limited to one session or entity), the requested state documents, and the entities those refer to, all read at one consistent point.

| Argument | Type | Required | Description |
|---|---|---|---|
| `query` | string |  | What you are about to work on, in natural language. Selects the most relevant memories. Omit to get the most recent ones. |
| `session` | string |  | Only include events of this session. |
| `entity` | [EntityRef](#entityref) |  | Focus on one entity, given as {id} or {type, name}: only memories and events linked to it are included. |
| `collection` | string |  | State collection to include documents from. Default: `default`. |
| `keys` | array of string |  | Keys of the state documents to include, at most 200. Omit to include the first documents of the collection. |
| `memory_limit` | integer |  | Maximum number of memories. Default: `8`. Maximum: `50`. |
| `event_limit` | integer |  | Maximum number of events. Default: `10`. Maximum: `200`. |
| `state_limit` | integer |  | Maximum number of state documents when keys is omitted. Default: `20`. Maximum: `200`. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `memories` | array of [MemoryHit](#memoryhit) | Relevant memories, best first. |
| `events` | array of [Event](#event) | The most recent matching events, in chronological order (oldest first). |
| `state` | array of [StateDoc](#statedoc) | The requested state documents. Keys that do not exist are left out. |
| `entities` | array of [Entity](#entity) | The entities that the returned memories and events link to, so their IDs can be read as names. |
| `mode` | string | How the memories were ranked: hybrid, vector, text or recent. |
| `notice` | string | Present when memory search could not run as requested. Explains why and what to do. |
| `seq` | integer | Log sequence number this context reflects. Pass it as as_of_seq to read the same point again. |

### memory_add

Store a piece of text for later recall. *(core)*

Use it for facts, preferences, decisions and lessons that should outlive the current conversation. Write one self-contained statement per memory ("Ada prefers TypeScript for new services"), not a transcript. Link the entities it is about so it can be found through them. To correct a memory, use memory_update instead of adding a contradicting one.

| Argument | Type | Required | Description |
|---|---|---|---|
| `content` | string | yes | The text to remember. One self-contained statement per memory recalls best. |
| `kind` | string |  | Free-form label for filtering, for example fact, preference, decision, episode or summary. |
| `metadata` | object |  | Arbitrary JSON object stored with the memory. Search filters match against it. |
| `entities` | array of [EntityRef](#entityref) |  | Entities this memory is about, each given as {id} or {type, name}. Named entities that do not exist yet are created. |
| `source` | string |  | Where this came from, for example an event ID or a URL. |
| `id` | string |  | Optional ID of your choosing, to make retries safe: adding an ID that exists fails with already_exists. Generated when omitted. |
| `embedding` | array of number |  | Advanced: a precomputed embedding to store instead of having the server embed the content. Must have the namespace's vector size, which on a server with an embedder is that embedder's; at most 16384 dimensions. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `memory` | [Memory](#memory) |  |

### memory_search

Find memories by meaning and keywords, or list the most recent ones. *(core, read-only)*

Give query in natural language. Results are ranked by a fusion of embedding similarity and keyword match; narrow them with kind, entity, a metadata filter or a time range. Without a query the newest memories are returned. Each hit carries score (ranking, comparable within one response) and, when available, vector_score (cosine similarity).

| Argument | Type | Required | Description |
|---|---|---|---|
| `query` | string |  | What to look for, in natural language. Omit to list the most recent memories. |
| `limit` | integer |  | Maximum number of memories to return. Default: `10`. Maximum: `100`. |
| `mode` | string, one of hybrid \| vector \| text \| recent |  | Ranking method. hybrid fuses meaning and keywords and is right for almost every query; vector ranks by embedding similarity only; text by keywords only; recent lists newest first and ignores the query. Default: `hybrid`. |
| `kind` | string |  | Only memories with this kind. |
| `entity` | [EntityRef](#entityref) |  | Only memories linked to this entity, given as {id} or {type, name}. |
| `filter` | object |  | Only memories whose metadata matches, for example {"project": "atlas", "priority": {"$gte": 2}}. Operators: $eq $ne $gt $gte $lt $lte $in $nin $exists $and $or $not. |
| `since` | timestamp |  | Only memories created at or after this time (RFC 3339). |
| `until` | timestamp |  | Only memories created before this time (RFC 3339). |
| `min_similarity` | number |  | Drop results whose embedding similarity to the query (vector_score) is below this value. Useful values depend on the embedder. |
| `include_embedding` | boolean |  | Include each memory's embedding vector in the response. |
| `vector` | array of number |  | Advanced: a precomputed query embedding, used instead of embedding the query text. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `memories` | array of [MemoryHit](#memoryhit) | Matching memories, best first. |
| `mode` | string | How the results were actually ranked: hybrid, vector, text or recent. |
| `notice` | string | Present when the search could not run as requested, for example when vector search is unavailable. Explains why and what to do. |

### memory_get

Fetch one memory by ID. *(read-only)*

| Argument | Type | Required | Description |
|---|---|---|---|
| `id` | string | yes | ID of the memory. |
| `include_embedding` | boolean |  | Include the memory's embedding vector in the response. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `memory` | [Memory](#memory) |  |

### memory_update

Change a memory's text, kind, metadata, links or source, keeping its ID. *(core)*

Only the fields you pass change. Use this when a remembered fact turns out to be wrong or out of date. The previous version stays reachable through time travel (as_of).

| Argument | Type | Required | Description |
|---|---|---|---|
| `id` | string | yes | ID of the memory to change. |
| `content` | string |  | New text. The memory is re-embedded. |
| `kind` | string |  | New kind label. |
| `metadata` | object |  | New metadata. Replaces the old object unless merge_metadata is true. |
| `merge_metadata` | boolean |  | Merge metadata into the existing object (JSON merge patch: null removes a key) instead of replacing it. |
| `entities` | array of [EntityRef](#entityref) |  | New list of linked entities. Replaces the old list. |
| `source` | string |  | New source. |
| `embedding` | array of number |  | Advanced: a precomputed embedding for the new content. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `memory` | [Memory](#memory) |  |

### memory_delete

Delete a memory by ID. *(core, destructive)*

Deleting an ID that does not exist is not an error; the response says whether anything was deleted.

| Argument | Type | Required | Description |
|---|---|---|---|
| `id` | string | yes | ID of the memory to delete. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `deleted` | boolean | True if something was deleted; false if there was nothing to delete. |

### state_put

Create or replace a JSON document under a key. *(core)*

State is for things that have a current value and are read back by key: task lists, plans, progress, settings, checkpoints. Every write returns a new version. To update safely when others may be writing, pass the version you read as if_version; on version_conflict, read again and retry. Use merge to change some keys of an object without resending all of it.

| Argument | Type | Required | Description |
|---|---|---|---|
| `collection` | string |  | Collection to write to. Collections group related documents, for example tasks or settings. Default: `default`. |
| `key` | string | yes | Key of the document within the collection. |
| `value` | any JSON | yes | The JSON value to store. Any JSON type; objects are the most useful. |
| `if_version` | integer |  | Compare-and-swap: write only if the document is currently at this version. Use 0 to write only if the document does not exist. On a mismatch the call fails with version_conflict and changes nothing. |
| `merge` | boolean |  | Merge value into the existing object (JSON merge patch: null removes a key) instead of replacing the whole document. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `document` | [StateDoc](#statedoc) |  |

### state_get

Read the JSON document stored under a key. *(core, read-only)*

Fails with not_found if the key does not exist. The returned version is what to pass as if_version on a following state_put.

| Argument | Type | Required | Description |
|---|---|---|---|
| `collection` | string |  | Collection the document is in. Default: `default`. |
| `key` | string | yes | Key of the document. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `document` | [StateDoc](#statedoc) |  |

### state_list

List the documents of a collection in key order. *(core, read-only)*

Narrow the listing with a key prefix or a filter on the documents' fields. Results are paged with next_cursor.

| Argument | Type | Required | Description |
|---|---|---|---|
| `collection` | string |  | Collection to list. Default: `default`. |
| `prefix` | string |  | Only documents whose key starts with this. |
| `filter` | object |  | Only documents whose value is an object matching this, for example {"status": "open"}. Operators: $eq $ne $gt $gte $lt $lte $in $nin $exists $and $or $not. |
| `limit` | integer |  | Maximum number of documents to return. Default: `50`. Maximum: `1000`. |
| `cursor` | string |  | Pass next_cursor from the previous response to get the next page. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `documents` | array of [StateDoc](#statedoc) |  |
| `next_cursor` | string | Present when there are more results. |

### state_delete

Delete the document stored under a key. *(core, destructive)*

Deleting a key that does not exist is not an error; the response says whether anything was deleted. The document's earlier versions are erased with it: state_history then starts at the delete. They remain readable with as_of until compaction removes that part of the history.

| Argument | Type | Required | Description |
|---|---|---|---|
| `collection` | string |  | Collection the document is in. Default: `default`. |
| `key` | string | yes | Key of the document to delete. |
| `if_version` | integer |  | Compare-and-swap: delete only if the document is currently at this version. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `deleted` | boolean | True if something was deleted; false if there was nothing to delete. |

### state_history

List the recent versions of a document, newest first. *(read-only)*

Shows how a document changed, including deletes. Only the most recent versions are listed, and none from before the last delete; use as_of on state_get to read further back.

| Argument | Type | Required | Description |
|---|---|---|---|
| `collection` | string |  | Collection the document is in. Default: `default`. |
| `key` | string | yes | Key of the document. |
| `limit` | integer |  | Maximum number of versions to return. Default: `20`. Maximum: `1000`. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `versions` | array of [StateDoc](#statedoc) | Versions of the document, newest first. A version with deleted set marks a delete. |

### event_append

Append an event to the timeline: a message, a tool call, an action, an observation, an error. *(core)*

The timeline is the record of what happened and in what order. Events are never changed after they are written. Set session to group the events of one run, tool/status/duration_ms/payload to log a tool call, and parent_id to link an effect to its cause. Use event_append for what happened and memory_add for what should be remembered about it.

| Argument | Type | Required | Description |
|---|---|---|---|
| `type` | string | yes | What kind of event this is. Use a small fixed vocabulary, for example message, tool_call, action, observation, decision, error. |
| `actor` | string |  | Who or what produced the event, for example user, assistant or agent:planner. |
| `session` | string |  | Groups the events of one run, conversation or task, so they can be read back together. |
| `tool` | string |  | Tool name, for tool calls. |
| `status` | string |  | Outcome, for example ok or error. |
| `duration_ms` | integer |  | How long the action took, in milliseconds. |
| `payload` | any JSON |  | Arbitrary JSON detail, for example {"input": ..., "output": ...} for a tool call or {"text": ...} for a message. |
| `entities` | array of [EntityRef](#entityref) |  | Entities this event involves, each given as {id} or {type, name}. Named entities that do not exist yet are created. |
| `parent_id` | string |  | ID of the event that caused this one, for example the tool call an observation answers. |
| `ts` | timestamp |  | When the event happened (RFC 3339). Defaults to now. Set it when recording past events. |
| `id` | string |  | Optional ID of your choosing, to make retries safe: appending an ID that exists fails with already_exists. Generated when omitted. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `event` | [Event](#event) |  |

### event_list

Read the timeline, newest first by default. *(core, read-only)*

Filter by session, type, actor, tool, status, entity, cause or time range. Results are paged with next_cursor.

| Argument | Type | Required | Description |
|---|---|---|---|
| `types` | array of string |  | Only events of these types. |
| `session` | string |  | Only events of this session. |
| `actor` | string |  | Only events by this actor. |
| `tool` | string |  | Only events for this tool. |
| `status` | string |  | Only events with this status. |
| `entity` | [EntityRef](#entityref) |  | Only events involving this entity, given as {id} or {type, name}. |
| `parent_id` | string |  | Only events caused by this event. |
| `since` | timestamp |  | Only events at or after this time (RFC 3339). |
| `until` | timestamp |  | Only events before this time (RFC 3339). |
| `order` | string, one of desc \| asc |  | desc returns the newest events first; asc the oldest first. Default: `desc`. |
| `limit` | integer |  | Maximum number of events to return. Default: `50`. Maximum: `1000`. |
| `cursor` | string |  | Pass next_cursor from the previous response to get the next page. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `events` | array of [Event](#event) |  |
| `next_cursor` | string | Present when there are more results. |

### event_get

Fetch one event by ID. *(read-only)*

| Argument | Type | Required | Description |
|---|---|---|---|
| `id` | string | yes | ID of the event. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `event` | [Event](#event) |  |

### entity_resolve

Get the canonical entity for a name, creating it if it does not exist. *(core)*

Use it to turn a mention ("ACME Inc.", "the billing service") into a stable entity ID. A name matches an existing entity of the same type when it equals its name or an alias, ignoring case and punctuation. Similar-looking entities are returned as candidates rather than matched silently; if a candidate is the same thing, call entity_merge. You rarely need this before memory_add or event_append: both accept entities as {type, name} and resolve them the same way.

| Argument | Type | Required | Description |
|---|---|---|---|
| `type` | string | yes | Entity type, for example person, org, project, repo or file. Lowercased. |
| `name` | string | yes | The name as you encountered it. Matching ignores case and punctuation. |
| `aliases` | array of string |  | Other names for the entity. Used only if the entity is created by this call. |
| `attributes` | object |  | Arbitrary JSON object describing the entity. Used only if the entity is created by this call. |
| `create` | boolean |  | Create the entity when nothing matches. Set false to look up without creating. Default: `true`. |
| `min_similarity` | number |  | Accept the closest existing entity of this type as a match when its name similarity is at least this value (0 to 1; 0.8 is a reasonable choice). Off by default: only exact name and alias matches count. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `entity` | [Entity](#entity) | The matching or newly created entity. Absent when nothing matched and create was false. |
| `created` | boolean | True if this call created the entity. |
| `matched_by` | string | How an existing entity was matched: name, alias or similar. |
| `candidates` | array of [EntityCandidate](#entitycandidate) | Existing entities of the same type with similar names, best first. If one of them is the same real-world thing, merge with entity_merge. |

### entity_get

Fetch an entity by ID, or by type and name. *(read-only)*

Pass id, or both type and name. An ID that was merged into another entity returns the surviving entity.

| Argument | Type | Required | Description |
|---|---|---|---|
| `id` | string |  | ID of an existing entity. Use this or type and name. |
| `type` | string |  | Entity type, used together with name. |
| `name` | string |  | Entity name, matched against names and aliases of the given type. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `entity` | [Entity](#entity) |  |

### entity_list

List entities, ordered by type and name. *(read-only)*

Filter by type, or by text contained in a name or alias. Results are paged with next_cursor.

| Argument | Type | Required | Description |
|---|---|---|---|
| `type` | string |  | Only entities of this type. |
| `query` | string |  | Only entities with a name or alias containing this text. Matching ignores case and punctuation. |
| `limit` | integer |  | Maximum number of entities to return. Default: `50`. Maximum: `1000`. |
| `cursor` | string |  | Pass next_cursor from the previous response to get the next page. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `entities` | array of [Entity](#entity) |  |
| `next_cursor` | string | Present when there are more results. |

### entity_update

Rename an entity, change its aliases, or change its attributes.

Only the fields you pass change. Use add_aliases when you learn another name for something you already know.

| Argument | Type | Required | Description |
|---|---|---|---|
| `id` | string | yes | ID of the entity to change. |
| `name` | string |  | New canonical name. The old name stops resolving unless you also add it as an alias. |
| `aliases` | array of string |  | New alias list. Replaces the old list. |
| `add_aliases` | array of string |  | Aliases to add to the existing list. |
| `attributes` | object |  | New attributes. Replaces the old object unless merge_attributes is true. |
| `merge_attributes` | boolean |  | Merge attributes into the existing object (JSON merge patch: null removes a key) instead of replacing it. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `entity` | [Entity](#entity) |  |

### entity_merge

Fold one entity into another when both are the same real-world thing. *(destructive)*

The entity given as into survives and takes on the other's names and attributes. Every memory and event linked to the merged entity now links to the survivor, and the merged ID keeps resolving to it. This cannot be undone.

| Argument | Type | Required | Description |
|---|---|---|---|
| `from` | string | yes | ID of the duplicate entity, which is folded in and stops existing on its own. |
| `into` | string | yes | ID of the entity to keep. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `entity` | [Entity](#entity) | The surviving entity, which now carries the merged entity's names and attributes. |
| `merged` | string | ID of the entity that was folded in. It keeps resolving to the survivor. |
| `memories` | integer | Number of memories that were linked to the merged entity and now point at the survivor. |
| `events` | integer | Number of events that involved the merged entity and now point at the survivor. |

### namespace_list

List the namespaces that exist. *(read-only)*

Takes no arguments.

Returns:

| Field | Type | Description |
|---|---|---|
| `namespaces` | array of [NamespaceInfo](#namespaceinfo) | Every namespace that has been written to, by name. |
| `default` | string | The namespace used when a request names none. |

### namespace_stats

Count what a namespace holds and report its latest sequence number. *(read-only)*

| Argument | Type | Required | Description |
|---|---|---|---|
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |
| `as_of` | timestamp |  | Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now. |
| `as_of_seq` | integer |  | Time travel: answer as things were right after the write with this log sequence number. |

Returns:

| Field | Type | Description |
|---|---|---|
| `name` | string |  |
| `exists` | boolean | False if nothing has ever been written to this namespace. |
| `seq` | integer | Sequence number of the latest write. |
| `updated_at` | timestamp | Time of the latest write. |
| `memories` | integer |  |
| `state_docs` | integer |  |
| `collections` | object of integer | Live document count per state collection. |
| `events` | integer |  |
| `entities` | integer |  |
| `embedder` | string | Embedder that produced this namespace's vectors. |
| `dimensions` | integer | Size of this namespace's embedding vectors. |
| `log_bytes` | integer | Size of the write-ahead log on disk. |
| `snapshot_seq` | integer | Sequence number of the newest snapshot on disk. Opening the namespace replays only the records after it. |
| `oldest_seq` | integer | The earliest as_of_seq that can still be read. Absent when the whole history is kept; set once compaction has removed older history. |
| `oldest_time` | timestamp | Commit time of oldest_seq: the earliest as_of that can still be read, apart from times before the namespace's first write, which read as empty. |
| `purges` | integer | How many log_purge calls have removed values from this namespace's history. Holdfast 0.1.0 cannot open a namespace that has been purged. |

### namespace_reembed

Rebuild a namespace's vectors with the server's current embedder. *(admin)*

Run this after changing the embedding model, or after enabling one on a namespace written without. The namespace stays usable meanwhile; memories not yet re-embedded are found by keywords only.

| Argument | Type | Required | Description |
|---|---|---|---|
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `embedder` | string | Embedder the namespace's vectors now come from. |
| `dimensions` | integer | Size of the namespace's vectors. |
| `reembedded` | integer | Number of memories that were given a new vector. |

### namespace_compact

Snapshot a namespace now and drop the history its retention settings no longer keep. *(admin)*

This happens on its own every few thousand writes. Run it to make deletions physical without waiting: once the history that held a deleted value is older than the server's retention (--retain-for, --retain-records), compaction deletes the log files and snapshots that contain it. With the default retention, which keeps everything, it only writes a snapshot, so that the next start is fast. Reads before oldest_seq fail afterwards.

| Argument | Type | Required | Description |
|---|---|---|---|
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `snapshot_seq` | integer | Sequence number of the newest snapshot. Opening the namespace replays only the records after it. |
| `oldest_seq` | integer | The earliest point time travel can still read (as_of_seq). 0 means the whole history is kept. |
| `oldest_time` | timestamp | Commit time of oldest_seq. Absent when the whole history is kept. |
| `segments_dropped` | integer | Log segment files deleted by this call. |
| `bytes_dropped` | integer | Bytes of log deleted by this call. |
| `snapshots_deleted` | integer | Older snapshot files deleted by this call. |

### namespace_delete

Permanently delete a namespace with everything in it, including its history. *(admin, destructive)*

Everything in the namespace is removed from disk at once, including its history. It cannot be undone.

| Argument | Type | Required | Description |
|---|---|---|---|
| `namespace` | string | yes | Namespace to delete. There is no default: it must be named. |
| `confirm` | string | yes | Must repeat the namespace name exactly. A guard against deleting the wrong one. |

Returns:

| Field | Type | Description |
|---|---|---|
| `deleted` | boolean | True if something was deleted; false if there was nothing to delete. |

### log_read

Read a namespace's append-only log: every change ever made, in order. *(admin, read-only)*

This is the audit trail and the change feed. Remember next_after_seq and pass it as after_seq to follow changes exactly once. Records carry complete images, including values that were later deleted, which is why this is an operator-level operation. When the server compacts history (--retain-for, --retain-records), the log starts at the oldest record kept, and after_seq before it is an error naming oldest_seq.

| Argument | Type | Required | Description |
|---|---|---|---|
| `after_seq` | integer |  | Return records with sequence numbers greater than this. Start at 0; then pass next_after_seq from each response. Default: `0`. |
| `limit` | integer |  | Maximum number of records to return. Default: `100`. Maximum: `1000`. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `records` | array of [Record](#record) | Records in log order. |
| `next_after_seq` | integer | Pass this as after_seq to continue reading where this page ended. |
| `last_seq` | integer | Sequence number of the newest record in the namespace. When next_after_seq equals it, you are caught up. |

### log_purge

Remove the values of named memories, state documents, events or entities from the whole history, for good. *(admin, destructive)*

Deleting stops a value from being returned, but the history keeps it: as_of and log_read still show it. Use log_purge when a value must be gone for good, such as a leaked secret or personal data under an erasure request. Name each item by ID, or by collection and key; purge never matches by content, so search first. A memory or state document that still exists is deleted. Every earlier record of the items is replaced by a stub that keeps only IDs, keys, versions and times, and snapshots and files of incomplete writes are rewritten or deleted. Events and entities stay as such stubs, marked purged. An entity must be purged together with every entity it was merged with (the survivor and everything merged into it); otherwise the purge is refused with failed_precondition and details.required lists the IDs to add. The IDs and keys themselves and reason stay in the log as the audit trail. Writes to the namespace wait while it runs. It cannot be undone, and Holdfast 0.1.0 can no longer open the namespace afterwards.

| Argument | Type | Required | Description |
|---|---|---|---|
| `targets` | array of [PurgeTarget](#purgetarget) | yes | The items whose values to remove from the history, by ID or by collection and key (1 to 1000). Search first to find them; purge never matches by content. |
| `reason` | string | yes | A short label kept in the log with the purge, for the audit trail, for example erasure-request-1234. Never the purged content. |
| `namespace` | string |  | Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace. |

Returns:

| Field | Type | Description |
|---|---|---|
| `seq` | integer | Sequence number of the history.purge record. |
| `records_redacted` | integer | Log records whose values were replaced by stubs. |
| `segments_rewritten` | integer | Log segment files rewritten. |
| `snapshots_rewritten` | integer | Snapshot files rewritten without the values. |
| `snapshots_deleted` | integer | Snapshot files deleted because they could not be read, and so could not be rewritten. |
| `torn_files_deleted` | integer | Files of incomplete writes, set aside by crash recovery, that were deleted because they may hold a value. |

## Record types

### Entity

| Field | Type | Description |
|---|---|---|
| `id` | string | Unique ID, prefixed ent_. |
| `type` | string | Entity type, for example person, org, project, repo or file. |
| `name` | string | Canonical display name. |
| `aliases` | array of string | Other names that resolve to this entity. |
| `attributes` | object | Arbitrary JSON object describing the entity. |
| `merged_from` | array of string | IDs of entities that were merged into this one. They still resolve here. |
| `created_at` | timestamp |  |
| `updated_at` | timestamp |  |
| `seq` | integer | Log sequence number of the last write to this record. |
| `purged` | boolean | True for a stub left by log_purge: the values of this entity were removed from the history, and only its id, type, merged_from, times and seq remain. |

### EntityCandidate

| Field | Type | Description |
|---|---|---|
| `entity` | [Entity](#entity) |  |
| `score` | number | Name similarity from 0 to 1 (trigram overlap). |

### EntityRef

| Field | Type | Description |
|---|---|---|
| `id` | string | ID of an existing entity. Use this or type and name. |
| `type` | string | Entity type, used together with name. |
| `name` | string | Entity name, matched against names and aliases of the given type. |

### Event

| Field | Type | Description |
|---|---|---|
| `id` | string | Unique ID, prefixed evt_. |
| `type` | string | What kind of event this is, for example message, tool_call, action, observation, error. |
| `actor` | string | Who or what produced the event, for example user, assistant or agent:planner. |
| `session` | string | Groups the events of one run, conversation or task. |
| `parent_id` | string | ID of the event that caused this one. |
| `tool` | string | Tool name, for tool-call events. |
| `status` | string | Outcome, for example ok or error. |
| `duration_ms` | integer | How long the action took, in milliseconds. |
| `payload` | any JSON | Arbitrary JSON detail, for example a tool call's input and output. |
| `entities` | array of string | IDs of the entities this event involves. |
| `ts` | timestamp | When the event happened. |
| `seq` | integer | Log sequence number, which orders events by when they were recorded. |
| `purged` | boolean | True for a stub left by log_purge: the values of this event were removed from the history, and only its id, type, ts and seq remain. |

### Memory

| Field | Type | Description |
|---|---|---|
| `id` | string | Unique ID, prefixed mem_. |
| `content` | string | The remembered text. |
| `kind` | string | Free-form label such as fact, preference, decision, episode or summary. |
| `metadata` | object | Arbitrary JSON object stored with the memory. Search filters apply to it. |
| `entities` | array of string | IDs of the entities this memory is about. |
| `source` | string | Provenance, for example an event ID or a URL. |
| `created_at` | timestamp |  |
| `updated_at` | timestamp |  |
| `seq` | integer | Log sequence number of the last write to this record. |
| `embedding` | array of number | Unit-length embedding vector. Present only when include_embedding is true. |
| `purged` | boolean | True for a stub left by log_purge: the values of this memory were removed from the history, and only its id, times and seq remain. |

### MemoryHit

| Field | Type | Description |
|---|---|---|
| `id` | string | Unique ID, prefixed mem_. |
| `content` | string | The remembered text. |
| `kind` | string | Free-form label such as fact, preference, decision, episode or summary. |
| `metadata` | object | Arbitrary JSON object stored with the memory. Search filters apply to it. |
| `entities` | array of string | IDs of the entities this memory is about. |
| `source` | string | Provenance, for example an event ID or a URL. |
| `created_at` | timestamp |  |
| `updated_at` | timestamp |  |
| `seq` | integer | Log sequence number of the last write to this record. |
| `embedding` | array of number | Unit-length embedding vector. Present only when include_embedding is true. |
| `purged` | boolean | True for a stub left by log_purge: the values of this memory were removed from the history, and only its id, times and seq remain. |
| `score` | number | Relevance used for ranking. Comparable within one response only. |
| `vector_score` | number | Cosine similarity between query and memory, from -1 to 1. Use this for absolute thresholds. |
| `text_score` | number | BM25 keyword score. Higher is better; unbounded. |

### NamespaceInfo

| Field | Type | Description |
|---|---|---|
| `name` | string |  |
| `loaded` | boolean | Whether the namespace is currently held in memory. |

### PurgeTarget

| Field | Type | Description |
|---|---|---|
| `memory_id` | string | ID of a memory. It is deleted if it still exists. |
| `collection` | string | Collection of a state document, together with key. Defaults to default. |
| `key` | string | Key of a state document. It is deleted if it still exists. |
| `event_id` | string | ID of an event. It stays in the timeline as a stub with only its id, type and time. |
| `entity_id` | string | ID of an entity. It stays as a stub with only its id and type, and no name resolves to it. Name every entity it was merged with too: the survivor and everything merged into it. |

### Record

| Field | Type | Description |
|---|---|---|
| `seq` | integer | Position in the namespace log, starting at 1 with no gaps. |
| `ts` | timestamp | Commit time. Never decreases along the log. |
| `op` | string | What changed: namespace.meta, memory.put, memory.delete, state.put, state.delete, event.append, entity.put, entity.merge or history.purge. |
| `actor` | string | Identity of the caller that made the change, for example key:ci for the API key named ci. Absent when callers are anonymous (no API keys set). |
| `data` | any JSON | The complete new image of what changed. |

### StateDoc

| Field | Type | Description |
|---|---|---|
| `collection` | string | Collection the document belongs to. |
| `key` | string | Key of the document within its collection. |
| `value` | any JSON | The stored JSON value. Any JSON type. |
| `version` | integer | Per-key version: 1 on first write, +1 on every write or delete. Pass as if_version for compare-and-swap. |
| `deleted` | boolean | True for the tombstone left by a delete. Appears in history only. |
| `created_at` | timestamp |  |
| `updated_at` | timestamp |  |
| `seq` | integer | Log sequence number of this version. |
| `purged` | boolean | True for a stub left by log_purge: the values of this document were removed from the history, and only its key, version, times and seq remain. |
