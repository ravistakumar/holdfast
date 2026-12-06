# AGENTS.md

Instructions for AI coding agents working **in this repository**. (To make an
agent *use* Holdfast as its memory, see [`docs/agent-guide.md`](docs/agent-guide.md).)

Holdfast is a durable memory and state engine for AI agents: a Go program with
no dependencies outside the standard library.

## Commands

```bash
make check    # gofmt check + go vet + all tests with -race. Run before finishing any change.
make e2e      # starts the real binary on localhost and runs the docs' commands as printed (python3, curl).
              # Run it after changing an operation's input or output, the CLI, MCP, or a document.
make test     # tests only
make docs     # regenerate docs/api.md; required after any change to api/ops.go or its types
make build    # ./bin/holdfast
go test -race -count=1 -run TestName ./engine/   # one test
```

There is nothing to install and no service to start. Tests need no network.
`make e2e` binds ports on 127.0.0.1; in a sandbox that forbids that, say so
instead of skipping it silently.

## Layout

```
engine/           storage engine: one append-only log per namespace + in-memory state derived from it
  state.go          the state machine: apply(record). Pure and deterministic.
  engine.go         namespaces, batches (resolve -> log -> apply), time-travel snapshots
  memory.go statedocs.go events.go entities.go reader.go   the operations on each kind of data
api/              ops.go = THE list of operations. schema.go derives JSON Schemas from Go types.
server/           HTTP transport (auth, origin guard, metrics). Stateless.
mcp/              MCP transport (Streamable HTTP + stdio). Stateless.
cmd/holdfast/     CLI. Operation commands are generated from the schemas in api/.
client/           Go client.   embed/  embedders.   internal/  wal, vector, textindex, filter, jsonx, ulid.
docs/api.md       GENERATED. Never edit by hand.
scripts/e2e.py    end-to-end check of the built binary and of the documentation's commands.
```

## Rules that must hold

1. **State changes only through the log.** Stage a record (`batch.add` decodes it again from the bytes that will be logged, and refuses it if that fails), append it, then apply what was decoded. Never mutate `state` anywhere but `state.applyImage` and the functions it calls.
2. **Determinism.** Resolve clocks, IDs and embeddings *before* a record is written. `apply` must not read the clock, generate IDs, call an embedder, or depend on map iteration order for anything observable.
3. **Full images.** Records carry the complete new value, not a diff.
4. **One definition per operation.** Add operations in `api/ops.go` only. Never hand-write an HTTP route, an MCP tool or a CLI command for one.
5. **No new dependencies.** `go.mod` has none. Do not add one; propose it in an issue instead.
6. **`engine/` knows nothing about HTTP, MCP, users or tenants.**
7. **Log format changes must keep reading old logs.** Add cases, never repurpose one.
8. **Recovery never discards a record that may have been acknowledged.** Only `internal/wal` decides what is an interrupted write, and it must be able to prove it. Do not add code that truncates, rewrites or skips part of a log.

## How to do common things

- **Add an operation:** entry in `api/ops.go` (write `Summary`/`Description`/`desc` for a model reading a tool list) → engine method if needed → `make docs` → tests in `engine/` and `api/`.
- **Add a field to an operation:** add it to the Go type with `json:"name,omitempty"` and a `desc` tag → `make docs`. A field without `omitempty` is *required*.
- **Add a log record type:** new `Op...` constant and image type in `engine/state.go`, a case in `decodeImage` (everything that can be checked without the state) and one in `applyImage` (check before changing anything), and extend `workload` in `engine/engine_test.go` so the replay-equivalence test covers it.
- **Write to a namespace:** `w := ns.lockWrites(); defer w.unlock()`, then `begin`, `add`, `commit`, build the answer from `ns.st`, and end with `w.durable()`. It releases the lock before waiting for the flush, which is what lets concurrent writers share one fsync; never report a write as done before it returns nil.
- **Return an error:** `engine.Errorf(engine.CodeX, "what was wrong and how to fix it")`. Use the existing codes; they map to HTTP statuses in `api.HTTPStatus`.

## Testing conventions

- Hermetic: `t.TempDir()`, no sockets (`httptest.NewRecorder` + `handler.ServeHTTP`, or an `http.RoundTripper` stub), no sleeps.
- Always run with `-race`.
- A change to engine behaviour needs a test that fails without it. Anything written must also survive a restart: see `TestReplayReproducesLiveState`.
- `TestReferenceIsUpToDate` fails when `docs/api.md` is stale: run `make docs`.
- Examples and code blocks in the documentation are executed by `make e2e`. When you change what an operation returns, update them in the same change.

## Style

- `gofmt`. Comments say why. Exported identifiers have doc comments.
- Error messages and operation descriptions are read by language models: be concrete and say what to do next.
- Prefer the simple structure behind an interface over the clever one.

## Do not

- Do not edit `docs/api.md` by hand, or weaken a test to make it pass.
- Do not log secrets (API keys, embedder keys) or put them in command-line flags.
- Do not commit data directories (`holdfast-data/`) or binaries.
