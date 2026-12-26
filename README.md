# Holdfast

**Memory that survives your agent.** Your agent stops, crashes or comes back next week, and picks up where it left off. One program on your own machine, no database to run and no API key needed.

<p align="center"><a href="docs/demo.mp4"><img src="docs/demo.gif" alt="An agent learns three things, saves its plan and logs 200 observations. Then its process is killed. Every write had gone to one log on disk, so the next session finds all 200, reads the plan and resumes at the canary deploy." width="800"></a></p>

<p align="center"><sub>30 seconds, no sound. <a href="docs/demo.mp4">Sharper video</a>.</sub></p>

## Start

See the story from the film, for real, in about ten seconds:

```bash
git clone https://github.com/ravistakumar/holdfast && cd holdfast
make demo        # needs Go 1.24+; no network, no Docker
```

Then start a server of your own, with Go:

```bash
go install github.com/ravistakumar/holdfast/cmd/holdfast@v0.1.0 && holdfast serve
```

or with Docker:

```bash
docker run -d -p 127.0.0.1:4653:4653 -v holdfast-data:/data ghcr.io/ravistakumar/holdfast:0.1.0
```

It is now at `http://localhost:4653`. Leave it running and use a second terminal. Your data is in `./holdfast-data`, in the
folder you started it from, or in a volume with Docker. If `holdfast` is not found, add `$(go env GOPATH)/bin` to your
`PATH`. Ready-made binaries and other ways:
[docs/running.md](docs/running.md#install).

## Give your agent memory

For Claude Code, with the server running, in your project's folder:

```bash
claude mcp add --transport http holdfast http://localhost:4653/mcp
```

The agent gets tools to load what matters when a task starts, and to save what it learned and where it
stopped. It is told to use them, but nothing forces it to. Other agents, one memory per project, and running without a server: [docs/mcp.md](docs/mcp.md).

## How it works

```mermaid
flowchart TD
    A[Your agent] -->|HTTP, MCP or command line| B[Holdfast]
    B --> C[One log on disk<br/>every write is added at the end]
    C --> D[Memories, state, events<br/>rebuilt from the log]
    D -->|a new session| A
```

A write is confirmed only once it is on disk. Everything you search is rebuilt from that one log, so a crash cannot
leave the parts disagreeing.

| You need | Holdfast gives you |
|---|---|
| What the agent learned | **Memories**, found by words, or by meaning if you connect a model |
| Where it left off | **State**: JSON by key. Pass the version you read, and a write based on an old one is refused |
| What it did | **Events**, in order |
| Who "Ada" is | **Entities**: one record per person, project or thing |
| What it knew on Tuesday | **Time travel**: every read accepts `as_of` |

<details>
<summary><b>What the demo prints</b></summary>
<br>

A real run. Yours may also report a write that was made but not yet confirmed when the kill came; it is kept.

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

The code is [`examples/demo/main.go`](examples/demo/main.go), and a test runs it on every `make check`.

</details>

[ARCHITECTURE.md](ARCHITECTURE.md) has the design and its trade-offs, and [docs/benchmarks.md](docs/benchmarks.md) the
speed.

## Or call it yourself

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

The answer, laid out and with the ids, times and part scores left out:

```json
{"memories": [{
  "content": "Ada prefers TypeScript for front ends and Go for new services",
  "kind": "preference",
  "score": 1
}]}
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

All 26 operations with their real answers: [docs/usage.md](docs/usage.md). Out of the box, search matches words, not
meaning. To search by meaning, [connect an embeddings model](docs/search.md), such as one on Ollama.

## From your code

<details>
<summary><b>Python and TypeScript</b></summary>
<br>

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

</details>

## Settings

Everything has a working default. **Without `HOLDFAST_API_KEYS`, anyone who can reach the port can read and change
everything**, so Holdfast only listens on your own machine until you say otherwise. Set keys and put TLS in front before
you open it up: [docs/operating.md](docs/operating.md), which also covers backups and history.

<details>
<summary><b>Every setting</b></summary>
<br>

Set them as environment variables, or as the matching `holdfast serve` flags.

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

</details>

## Status

**Early: this is a `v0`, and the API may still change.** One machine at a time, with no replication. Memories in use are held in RAM.
History is kept forever by default, and a deleted memory can still be read as it was until you
[purge it](docs/running.md#removing-a-value-for-good). [All the limits](docs/limits.md).

## Open source, and the plan for a hosted version

Holdfast is Apache-2.0, and the engine in this repository will stay that way.
Self-hosting is not a trial: everything described above runs on your own
machine with no license key and no call home.

A managed service, Holdfast Cloud, is planned and not available yet. [What it will add, and where the line
is](docs/hosted-version.md).

## How this was built

Holdfast is Ravi Subedi's idea: an agent's memories, state and history should live in one place, under one order, and
survive a crash. The `curl`, Python and TypeScript examples on this page are run by the tests as
printed, and so is the demo.
[The decisions behind it](docs/how-it-was-built.md).

## More

[Every operation, with answers](docs/usage.md) · [API reference](docs/api.md) · [Operations at a glance](docs/operations.md) ·
[Running it](docs/running.md) · [Guide for agents](docs/agent-guide.md) · [MCP](docs/mcp.md) ·
[Architecture](ARCHITECTURE.md) · [Benchmarks](docs/benchmarks.md)

Contributions are welcome, from people and from AI coding agents: [CONTRIBUTING.md](CONTRIBUTING.md),
[AGENTS.md](AGENTS.md). [Changes](CHANGELOG.md) · [Security](SECURITY.md) · [Code of conduct](CODE_OF_CONDUCT.md)

[![License: Apache 2.0](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![CI](https://github.com/ravistakumar/holdfast/actions/workflows/ci.yml/badge.svg)](https://github.com/ravistakumar/holdfast/actions/workflows/ci.yml)
![Dependencies: none](https://img.shields.io/badge/dependencies-none-brightgreen.svg)
[![M8ven Score](https://m8ven.ai/badge/mcp/ravistakumar-holdfast-aexy8s?v=7ee13ef41dbe05417855c4def219f021)](https://m8ven.ai/mcp/ravistakumar-holdfast-aexy8s?s=readme)

[Apache License 2.0](LICENSE).
