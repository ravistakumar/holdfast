# Holdfast

**Memory that survives your agent.** Holdfast is a self-hosted memory and
state engine for AI agents: what an agent learns, where it left off and what
it did, kept durably and served over HTTP, MCP and a CLI. One Go binary, no
dependencies, one directory on disk.

<p align="center"><img src="docs/demo.gif" alt="Holdfast in 30 seconds" width="800"></p>

[![License: Apache 2.0](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![CI](https://github.com/ravistakumar/holdfast/actions/workflows/ci.yml/badge.svg)](https://github.com/ravistakumar/holdfast/actions/workflows/ci.yml)
![Dependencies: none](https://img.shields.io/badge/dependencies-none-brightgreen.svg)
[![M8ven Score](https://m8ven.ai/badge/mcp/ravistakumar-holdfast-aexy8s?v=7ee13ef41dbe05417855c4def219f021)](https://m8ven.ai/mcp/ravistakumar-holdfast-aexy8s?s=readme)

**The problem.** An agent that runs for hours, or comes back next week, loses
everything when its process ends. Keeping it means stitching together a
vector database for recall, a document store for state, an event table for
history, an audit log, and glue code to keep track of who "Ada" is, and then
hoping they all agree after a crash.

**What is different.**

- **Crash-safe by construction.** Every namespace is one append-only,
  checksummed log; everything else is derived from it. A write is
  acknowledged only once it is on disk, and every acknowledged write survives
  `kill -9` (the demo below does exactly that).
- **One API for the whole loop.** Memories found by keywords and by
  similarity, versioned state that refuses a stale write, an event timeline,
  entities, and time travel (`as_of` on every read), as 26 operations that are
  the same over HTTP, MCP and the CLI.
- **Nothing to operate.** No database to run, no model or API key needed to
  start (the built-in embedder matches words; plug in any OpenAI-compatible
  embeddings API for search by meaning), and `cp -R` is a backup.

## See it in ten seconds

```bash
git clone https://github.com/ravistakumar/holdfast && cd holdfast
make demo        # needs Go 1.24+; no network, no Docker
```

The demo starts an agent session in its own process, lets it learn a few
things and save its plan, kills it with SIGKILL in the middle of a burst of
writes, then opens the same data in a new session. This is a real run (yours
may also report a write that was made but not yet acknowledged when the kill
came; it is kept):

```
Holdfast demo: an agent is killed mid-task, and the next session resumes it.
Data: a new temporary directory, removed at the end.

Session 1  (its own process)
  learned 3 memories: canary procedure, Ada's rule, the 4.2 rollback lesson
  saved its plan:     tasks/release-4.3  next step = "canary deploy"
  logged a tool call: slack.post to #releases
  watching the canary, writing an observation per check...
  KILLED with SIGKILL (pid 94197) after 200 acknowledged observations

Session 2  (reopened the data directory in 8ms)
  acknowledged writes found: 200 of 200

  context_get("deploy release to payments service") returned:
    memory: Ada owns the payments service and wants a message in #releases before any deploy.
    memory: The payments service deploys with a canary: 5% of traffic for 30 minutes before the rest.
    memory: Release 4.2 was rolled back because the payments database migration locked the orders table.
    plan:   next step = "canary deploy" (version 1)

  resumed at "canary deploy", attempt 2 (plan is now version 2)
  as_of before the resume, the plan was still version 1: nothing is overwritten in place

Every write Holdfast acknowledged survived a kill -9. That is the whole point.
```

The code is [`examples/demo/main.go`](examples/demo/main.go), and a test runs
it on every `make check`.

## What you get

| You need | Holdfast gives you |
|---|---|
| Recall by meaning | **Memories**: text with hybrid vector + keyword search, metadata filters and time ranges |
| Current state | **State documents**: versioned JSON by key, with compare-and-swap and merge |
| What happened, in order | **Events**: an append-only timeline of messages, tool calls and actions |
| One identity per real-world thing | **Entities**: canonical people, projects and things, matched by name or alias; lookalike names are flagged for you to merge |
| "What did it know on Tuesday?" | **Time travel**: every read accepts `as_of` |
| An audit trail and change feed | **The log**: every change, in order, with its author |
| A way in for agents | **MCP**: every operation is a tool, at `/mcp` or over stdio |

> **Status: early.** The foundation works and is tested, but this is a `v0`:
> single node, and the API may still change. See [what is not there yet](#what-is-not-there-yet).

## Quick start

Start a server with a prebuilt binary for Linux or macOS from the
[releases page](https://github.com/ravistakumar/holdfast/releases) (checksums
and provenance included), or with Go 1.24 or newer:

```bash
go install github.com/ravistakumar/holdfast/cmd/holdfast@v0.1.0 && holdfast serve
```

or with Docker, from the published image or from a clone:

```bash
docker run -d -p 127.0.0.1:4653:4653 -v holdfast-data:/data ghcr.io/ravistakumar/holdfast:0.1.0
docker compose up -d   # from a clone, instead of the line above
```

Holdfast is now at `http://localhost:4653`, with its data in `./holdfast-data`
or in a Docker volume. [docs/running.md](docs/running.md#install) has every
way to install it. (On every push, CI starts the Docker Compose setup
and runs `examples/quickstart.sh` and the example programs against it; `make
e2e` runs the commands below, as printed, against the binary.)

Remember something, then find it again:

```bash
curl -s localhost:4653/v1/memory_add -d '{
  "content": "Ada prefers TypeScript for front ends and Go for new services",
  "kind": "preference",
  "entities": [{"type": "person", "name": "Ada"}]
}'
```

```bash
curl -s localhost:4653/v1/memory_search -d '{"query": "which language for a new service?"}'
```

```json
{"memories":[{"id":"mem_01m94zbqcxc7c2phqcxzk9r3t0","content":"Ada prefers TypeScript for front ends and Go for new services","kind":"preference","entities":["ent_01m94zbqcxc7c2phqcxzk9r3t1"],"created_at":"2026-12-06T06:06:19.549311Z","updated_at":"2026-12-06T06:06:19.549311Z","seq":3,"score":1,"vector_score":0.39079153537750244,"text_score":0.6832449220729796}],"mode":"hybrid"}
```

Keep state, safely, when several writers are involved (`if_version: 0` means
"only if it does not exist yet"; afterwards, pass the version you last read):

```bash
curl -s localhost:4653/v1/state_put -d '{"key": "plan", "value": {"step": 1}, "if_version": 0}'
```

Record what happened, then load everything relevant to a task in one call:

```bash
curl -s localhost:4653/v1/event_append -d '{"type": "tool_call", "tool": "web_search", "status": "ok", "session": "run-1"}'
```

```bash
curl -s localhost:4653/v1/context_get -d '{"query": "new service language", "session": "run-1", "keys": ["plan"]}'
```

[`docs/usage.md`](docs/usage.md) goes through all 26 operations this way,
with the real answer to each. [`examples/quickstart.sh`](examples/quickstart.sh)
runs a tour against a server and checks each answer, and
[`docs/running.md`](docs/running.md) covers installing, configuring, MCP
setup, backups and troubleshooting.

### Give an agent memory (MCP)

Holdfast speaks the Model Context Protocol, so an agent can use it with no
code at all. For Claude Code:

```bash
claude mcp add --transport http holdfast http://localhost:4653/mcp
```

Any MCP client that supports HTTP can use that URL. Add `?namespace=my-project`
to give each project its own memory. For clients that launch a command
instead, build the binary (`make build`) and use `holdfast mcp`:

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

With no server at all, `"args": ["mcp", "--data", "/path/to/holdfast-data"]`
has the agent's own `holdfast` process own the data directory instead (one
process at a time).

The agent is offered twelve tools (`context_get`, `memory_add`,
`memory_search`, `state_put`, `event_append`, ...) and is told how to use them:
load context when a task starts, store what is worth keeping, correct instead
of contradict. Whoever runs the server decides the most an agent can be given
(`HOLDFAST_MCP_TOOLS`); a connection can ask for fewer tools, never for more.
More in [`docs/agent-guide.md`](docs/agent-guide.md) and
[`examples/mcp.md`](examples/mcp.md).

### Search by meaning

Out of the box Holdfast embeds text with a built-in hashing embedder, so that
search works with no model, no API key and no network. It matches on shared
words and word fragments, not on meaning. For semantic recall, point Holdfast
at any OpenAI-compatible embeddings API (OpenAI, Ollama, vLLM, LM Studio). For
Ollama with Docker Compose, put this in a `.env` file next to
`docker-compose.yml`:

```dotenv
HOLDFAST_EMBEDDER=openai
HOLDFAST_EMBEDDER_URL=http://host.docker.internal:11434/v1
HOLDFAST_EMBEDDER_MODEL=nomic-embed-text
```

Without Docker, set the same variables in the environment of `make run` or
`holdfast serve`, with `HOLDFAST_EMBEDDER_URL=http://localhost:11434/v1`. With
no URL and no model, `openai` means OpenAI itself (`text-embedding-3-small`,
key in `HOLDFAST_EMBEDDER_API_KEY`). [`.env.example`](.env.example) has the
details.

## One API, three ways in

Every operation is the same JSON object in and JSON object out, whichever way
you call it:

| | |
|---|---|
| HTTP | `POST /v1/memory_search` with `{"query": "..."}` |
| MCP | tool `memory_search` with arguments `{"query": "..."}` |
| CLI | `holdfast memory_search --query "..."` |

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

The full reference is [`docs/api.md`](docs/api.md). It is generated from the
code, as are the JSON Schemas at `GET /v1/operations`, the OpenAPI document at
`GET /v1/openapi.json`, the MCP tool list and the CLI's flags, so they cannot
disagree with each other.

The API is built to be predictable, for people and for models:

- **Everything is a `POST` with a JSON object.** No path parameters, no verbs to guess.
- **Strict input.** An unknown field is an error that names the field you probably meant, not a silent no-op.
- **One error shape.** `{"error": {"code", "message", "details"}}`, with a small fixed set of codes. The message says how to fix the call.
- **Namespaces isolate.** Every operation takes `namespace` (default `default`): one per agent, user, project or tenant.
- **Nothing is lost quietly.** Updates and deletes are new entries in an append-only log; the past stays readable with `as_of`, as far back as the server keeps history (all of it, unless retention is set).

### From your code

Python and TypeScript have typed clients, generated from the same operation
registry as the server, so they cannot disagree with it about what an
operation takes or returns. Each is one file of standard-library code on top
of the generated layer, with no runtime dependencies. They are not on PyPI or
npm yet (the packages named `holdfast` there are unrelated projects, so do not
install those); install them from a clone of this repository:

```bash
pip install ./sdk/python                                       # Python 3.9+
```

(pip fetches setuptools 61 or newer to build it, so the install needs network
access unless that is already installed. The client is standard-library
Python, so `PYTHONPATH=sdk/python` works too, with no install.)

```python
from holdfast import Holdfast

hf = Holdfast()  # HOLDFAST_URL and HOLDFAST_API_KEY, else http://localhost:4653
hf.memory_add(content="Ada prefers Go for new services")
print(hf.memory_search(query="what does Ada prefer?").memories[0].content)
```

```typescript
import { Holdfast } from "holdfast-sdk"; // npm install <clone>/sdk/typescript, after npm run build there

const hf = new Holdfast(); // Node 20+, Deno, Bun, edge runtimes: anything with fetch (the .ts examples need Node 22.18+)
await hf.memoryAdd({ content: "Ada prefers Go for new services" });
console.log((await hf.memorySearch({ query: "what does Ada prefer?" })).memories[0]?.content);
```

Every operation is a method (`memory_add` in Python, `memoryAdd` in
TypeScript) whose result has the shape of the JSON answer: `memory_add`
returns `.memory`, `state_get` returns `.document`. Both raise `HoldfastError`
with `code`, `message` and `details`, and both have `update_state` /
`updateState` for compare-and-swap updates. In any other language an HTTP
client is the whole SDK: every call is the `curl` above.

| To... | Look at |
|---|---|
| see an agent's whole memory loop | [`examples/python/agent_memory.py`](examples/python/agent_memory.py), or the same in [TypeScript](examples/typescript/agent_memory.ts) |
| use the Python or TypeScript client | [`sdk/python`](sdk/python), [`sdk/typescript`](sdk/typescript) |
| call a server from Go | package [`client`](client/client.go) |
| use the engine inside a Go program, with no server | package `engine` and [`examples/embedded`](examples/embedded/main.go) |
| turn the operations into tool definitions for a model API | [`docs/agent-guide.md`](docs/agent-guide.md#5-turning-operations-into-tool-definitions) |

## How it works

```
   curl / SDK        MCP client         holdfast CLI
       |                 |                   |
       v                 v                   v
  +---------------------------------------------------+
  | server/  HTTP + auth      mcp/  MCP (HTTP, stdio) |   transports: stateless
  +---------------------------------------------------+
  | api/   one registry of typed operations           |   schemas, validation,
  |        hooks: authorize, audit, meter             |   policy seams
  +---------------------------------------------------+
  | engine/   per namespace:                          |
  |                                                   |
  |   append-only log  ==>  in-memory indexes         |   the log is the truth;
  |   (checksummed,         vectors | keywords        |   everything else is
  |    fsynced)             state | events | entities |   rebuilt from it
  +---------------------------------------------------+
                          |
                    data directory
```

Each namespace is one append-only, checksummed log on disk. Everything you
query, including the vector index, is derived from that log and can be rebuilt
from it. That single decision buys crash recovery, time travel, the audit
trail, the change feed and, later, replication. [`ARCHITECTURE.md`](ARCHITECTURE.md)
explains the design, its trade-offs, and the path from this single node to a
horizontally scaled and managed service.

For a sense of scale, on an Apple M4 iMac with the built-in embedder: a
hybrid search over 10,000 memories took about 1.5 ms, a state read under a
microsecond, and a write about 30 µs plus the disk flush, which concurrent
writers share. [docs/benchmarks.md](docs/benchmarks.md) says how these were
measured and how far to trust them; `make bench` reruns them on your hardware.

## Running it

Configuration is by environment variable (or the matching `holdfast serve`
flag). Everything has a working default.

| Variable | Default | Meaning |
|---|---|---|
| `HOLDFAST_ADDR` | `127.0.0.1:4653` | Address to listen on (`0.0.0.0:4653` in the Docker image) |
| `HOLDFAST_DATA_DIR` | `./holdfast-data` | Where the data lives (`/data` in the Docker image) |
| `HOLDFAST_API_KEYS` | none | Require a key: `secret`, or `name:secret,name:secret` |
| `HOLDFAST_EMBEDDER` | `hash` | `hash`, `openai` (any OpenAI-compatible API) or `none` |
| `HOLDFAST_EMBEDDER_URL` `_MODEL` `_API_KEY` `_DIMS` | `https://api.openai.com/v1` `text-embedding-3-small` none none | Settings for the `openai` embedder. `_DIMS` asks models that support it for shorter vectors (for `hash`, it sets the size, default 256) |
| `HOLDFAST_FSYNC` | `always` | `always`, `interval` or `never`: durability against speed |
| `HOLDFAST_NAMESPACE` | `default` | Namespace used by requests that name none |
| `HOLDFAST_MCP_TOOLS` | `core` | Largest tool set an agent can get over MCP: `core`, `all` or `admin` |
| `HOLDFAST_ALLOWED_ORIGINS` | none | Web origins whose pages may call the server from a browser |
| `HOLDFAST_MAX_NAMESPACES` | `10000` | Most namespaces the data directory may hold; a write that would create one more is refused with `failed_precondition`. `none` for no limit |
| `HOLDFAST_SNAPSHOT_EVERY` | `10000` | Records between snapshots of a namespace's state; `off` to disable |
| `HOLDFAST_VECTOR_INDEX` | `auto` | `auto`: from 20,000 vectors a namespace's vector search reads only the clusters that can hold the nearest ones (exact where vectors cluster, otherwise about 97% of the true top ten); `exact`: always scan every vector |
| `HOLDFAST_RETAIN_FOR` `HOLDFAST_RETAIN_RECORDS` | `all` `all` | How much history to keep: a duration (`720h`, `30d`) and/or a record count. Older log files are deleted |
| `HOLDFAST_LOG_LEVEL` `HOLDFAST_LOG_FORMAT` | `info` `text` | Logging (`json` for structured logs) |

Docker Compose passes all of these through from a `.env` file, except the
address and data directory, which the image sets; `HOLDFAST_PORT` (default
`4653`) picks the port published on localhost. Clients (the CLI, the SDKs,
`holdfast mcp --url`) read `HOLDFAST_URL` (default `http://localhost:4653`)
and `HOLDFAST_API_KEY`.

**Security.** Without `HOLDFAST_API_KEYS`, anyone who can reach the port can
read and change everything, which is why the defaults only listen on
localhost. Set keys before exposing the port, and put TLS in front (a reverse
proxy or your platform's load balancer). Requests from web pages are refused
unless their origin is allow-listed. See [`SECURITY.md`](SECURITY.md).

**Snapshots and history.** Every 10,000 records, and at shutdown, Holdfast
writes a snapshot of a namespace's state beside its log, so a restart loads
that and replays only what came after it. Snapshots are derived from the log
and checked against it; a damaged or stale one is ignored and rebuilt. By
default the whole history is kept, so the log grows without bound and
deleted data stays in it. Set `HOLDFAST_RETAIN_FOR` and/or
`HOLDFAST_RETAIN_RECORDS` to bound it: whole log files older than that are
deleted, a read before the oldest point kept fails with `invalid_argument`
naming `oldest_seq`, and data deleted before that point is gone from disk.
`namespace_compact` does this on demand. See
[ARCHITECTURE.md](ARCHITECTURE.md#snapshots-and-compaction).

**Backups.** The data directory is the whole database. Stop the server and
copy the directory, or snapshot the volume. Online backup and point-in-time
restore are on the roadmap; the log makes them straightforward.

**If a log is damaged.** Every record carries a checksum. A write that a crash
cut short is removed when its namespace is next opened, and the removed bytes
are kept beside the log in a `.torn` file. Damage anywhere else is never
repaired silently, because that would mean dropping records that were
acknowledged: the namespace refuses to open (`failed_precondition`) with a
message that names the file and offset and gives the two ways out, restoring
the namespace's directory from a backup or truncating the file there. Other
namespaces keep working.

**Operations.** `GET /healthz` and `/readyz` for probes, `GET /metrics` for
Prometheus (it needs a key once keys are set; the probes never do),
structured logs on stderr.

## What is not there yet

Holdfast is a foundation, and it is better to know its edges before you build
on it:

- **Single node.** One process owns a data directory. No replication or failover yet.
- **Memory-bound.** A namespace in use is held in RAM, indexes included. Opening one loads its latest snapshot and replays the records after it (about 0.04 s per 10,000 memories, however long the history). Idle namespaces are not unloaded yet.
- **History is kept forever by default.** Without `HOLDFAST_RETAIN_FOR` or `HOLDFAST_RETAIN_RECORDS` logs only grow, and deleted data stays in the log until its namespace is deleted. Retention is one setting for the whole server, not per namespace, and compaction deletes whole log files, so a deletion becomes physical only once everything else in its file is older than the retention bound too.
- **Deleting is not forgetting, by design.** `memory_delete` and `state_delete` stop a value from being returned, but any client that can read the namespace, including an agent over MCP with the default `core` tools, can still read it as it was with `as_of`. To remove a value from the history for good, an operator runs `log_purge` with its ID or key ([docs/running.md](docs/running.md#removing-a-value-for-good)); retention and deleting the namespace remove history wholesale. See [SECURITY.md](SECURITY.md).
- **Vector search can be approximate at scale.** Below 20,000 vectors per namespace every search is exact. Above that, a clustered index is exact where vectors cluster and finds about 97% of the true nearest ten where they do not (filtered searches stay exact); `HOLDFAST_VECTOR_INDEX=exact` turns it off. It is in memory and not built for hundreds of millions of vectors.
- **Similar-name lookups are scans too.** Resolving an entity by its exact name or an alias is a hash lookup, but reporting lookalikes compares a new name with every name of that type (about 2 ms at 10,000 entities).
- **No repair tool.** A damaged log is reported precisely, but acting on the report is manual.
- **Search returns the nearest memories, even weak ones.** Use `min_similarity`, or the `vector_score` and `text_score` on each hit, to cut off.
- **Simple access control.** API keys, all with full access. The seams for SSO, per-namespace permissions and audit export exist but are not filled in (see below).
- **Unverified corners.** On Windows the test suite passes in CI (an experimental job, so a failure there does not fail the build), but Holdfast has not otherwise been run there; macOS and Linux are where it has been used. The newest MCP revision (2026-07-28) is implemented from the specification and has not been tested against another implementation of it.

## Open source, and the plan for a hosted version

Holdfast is Apache-2.0, and the engine in this repository will stay that way.
Self-hosting is not a trial: everything described above runs on your own
machine with no license key and no call home.

A managed service, Holdfast Cloud, is planned: the same engine, operated for
you, with what is tedious to run yourself: high availability, backups and
point-in-time restore, autoscaling, managed embeddings, a console, and usage
metering. It is not available yet.

Features that mostly matter to large organizations (single sign-on,
fine-grained permissions, audit export, usage quotas) will be built against
the extension interfaces already in the code (`server.Authenticator`,
`api.Authorizer`, `api.AuditSink`, `api.Meter`) rather than by changing the
engine. Stating this now is deliberate: the line between open core and paid
extensions is set before anyone depends on it, not moved afterwards.

## How this was built

Holdfast is Ravi Subedi's idea: an agent's memories, state and history should
live in one place, under one order, and survive a crash. The decisions that
shaped it:

- **The log is the truth.** Each namespace is one append-only log, and
  everything you can query is rebuilt from it. Crash recovery, time travel and
  the audit trail all come from that one mechanism.
- **One definition per operation.** The HTTP endpoint, the MCP tool, the CLI
  command and the reference come from the same entry, so they cannot drift.
- **No dependencies.** One binary, builds that need no network, and nothing to
  audit but this repository.

[ARCHITECTURE.md](ARCHITECTURE.md) gives the reasons and the trade-offs.

How it is tested:

- **A replay test.** State changes only through the log, and
  `TestReplayReproducesLiveState` fails unless state rebuilt from the log is
  exactly the state the live engine had ([`AGENTS.md`](AGENTS.md)).
- **Executed documentation.** `make e2e` starts the real binary, runs the
  README's quick-start requests, its Python and TypeScript examples and the
  MCP example's requests exactly as printed and the agent guide's code with
  only the server address changed, kills the server in the middle of writing
  and restarts it on the same data.
- **Fuzzed parsers** for the log, snapshots and filters, and the crash demo
  at the top of this page runs as a test on every `make check`.
- **Reproducible numbers.** `make bench` reruns the benchmarks, and
  [docs/benchmarks.md](docs/benchmarks.md) says how far to trust them.

It is still a `v0`: [what is not there yet](#what-is-not-there-yet) lists its
edges.

## Contributing

Contributions are welcome, from people and from AI coding agents.
[`CONTRIBUTING.md`](CONTRIBUTING.md) is the guide; [`AGENTS.md`](AGENTS.md) is
the short version written for agents working in this repository. The only
tool you need is Go:

```bash
make check
```

`make e2e` goes one step further: it starts the real binary and runs the
README's `curl`, Python and TypeScript examples exactly as printed, along with
the other documentation's commands, the example programs and both SDKs' test
suites.

Please report security issues privately, as described in [`SECURITY.md`](SECURITY.md).
Everyone taking part is expected to follow the [Code of Conduct](CODE_OF_CONDUCT.md).

## License

[Apache License 2.0](LICENSE).
