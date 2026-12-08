# Contributing to Holdfast

Thank you for considering a contribution. This guide is for people and for AI
coding agents alike; agents should also read [`AGENTS.md`](AGENTS.md), which
is the same material in checklist form.

## Getting set up

You need Go 1.24 or newer and nothing else. There are no dependencies to
install and no services to start.

```bash
make check
```

That checks formatting, vets and runs every test with the race detector. It
takes well under a minute. CI runs the same, plus `make e2e` and the Docker
Compose quick start. Other useful targets:

| Command | What it does |
|---|---|
| `make run` | Build and run the server on `localhost:4653` |
| `make test` | Run the tests |
| `make docs` | Regenerate `docs/api.md` after changing an operation |
| `make build` | Build `./bin/holdfast` |
| `make e2e` | Start the real binary on localhost and run the documentation's commands as printed (needs `python3` and `curl`) |
| `./examples/quickstart.sh` | Exercise a running server end to end |

## Finding your way around

[`ARCHITECTURE.md`](ARCHITECTURE.md) explains the design and has a map of the
packages. The short version:

- `engine/` is the database. It knows nothing about HTTP or MCP.
- `api/ops.go` is the list of operations. Every transport is generated from it.
- `server/`, `mcp/` and `cmd/holdfast/` are thin layers that hold no state.

## What makes a change easy to accept

**It keeps the invariants.** A few rules hold the system together; changes
that bend them need a very good reason and a discussion first.

1. *The log is the truth.* State changes only by appending a record and
   applying it. Anything non-deterministic (time, random IDs, embeddings) is
   resolved **before** the record is written, and the apply step is a pure
   function of the record. The live path and replay must run the same code.
   A record is decoded again before it is logged, so nothing that cannot be
   read back is ever written, and recovery never drops a record that may have
   been acknowledged: damage is reported, not cut out.
2. *Records are full images.* A record carries the complete new value, never
   a diff against something that might have been compacted away.
3. *One definition per operation.* An operation exists in `api/ops.go` and
   nowhere else. Do not add a route, a tool or a CLI command by hand.
4. *No dependencies without discussion.* `go.mod` has none, on purpose. Open
   an issue before adding one.
5. *The engine stays ignorant.* No HTTP, no users, no tenancy logic in
   `engine/`. Policy belongs behind the interfaces in `api/` and `server/`.

**It is tested.** Every behaviour change comes with a test that fails without
it. Tests are hermetic: they use temporary directories, never open network
sockets (use `httptest.NewRecorder` and call the handler directly), and never
sleep to wait for something. If you change the engine, check that
`TestReplayReproducesLiveState` still covers your change: anything that is
written must come back identically after a restart.

**The documentation runs.** `make e2e` starts the real binary and executes the
README's quick-start requests, its Python and TypeScript examples and the
requests in the MCP example exactly as printed, and the agent guide's code
with only the server address changed. Run it when you change what an operation
accepts or returns, the CLI, the MCP endpoint, or any of those documents. If
it fails, a reader would have been misled: fix the code or the document.

**It is small and explained.** One logical change per pull request. Say what
the change is for and what you considered; link the issue if there is one.

**It reads like the rest.** Standard `gofmt`. Comments explain why, not what.
Error messages are written for whoever has to act on them, often a language
model: say what was wrong and how to fix it.

## Adding or changing an operation

1. Add or edit the entry in `api/ops.go`. Field descriptions (`desc` tags) and
   the operation's `Summary` and `Description` are read by models choosing a
   tool, so write them as instructions: when to use it, what to pass.
2. Implement the behaviour in `engine/` if it is new.
3. Run `make docs` to regenerate the reference.
4. Add tests: engine behaviour in `engine/`, the contract in `api/`.

The HTTP endpoint, MCP tool, CLI command, JSON Schemas and OpenAPI entry then
exist automatically.

Names are `noun_verb` in snake case (`memory_search`). Fields are snake case.
Input types are strict: adding an optional field is compatible, removing or
renaming one is a breaking change and needs to be called out.

## Changing the log format

Anything that changes how records are written or applied affects every
existing data directory. Such a change must keep reading the old form (add a
case; do not rewrite one), and needs a test that replays a log written the old
way. Raise it in an issue first.

## Contributions made with AI assistance

They are welcome, and held to the same standard as any other. You are
responsible for what you submit: read it, run it, and be able to explain it.
Please do not open pull requests that you have not built and tested, and do
not paste model output into issues as if it were a diagnosis you verified.
Saying which parts were machine-written is appreciated, not required.

## Sign-off

Holdfast is licensed under Apache-2.0, and contributions are accepted under
the same licence. Instead of a contributor licence agreement we use the
[Developer Certificate of Origin](https://developercertificate.org/): add a
`Signed-off-by` line to each commit to state that you have the right to submit
it.

```bash
git commit -s
```

## Reporting bugs and proposing features

Use the issue templates. For a bug, the most useful things are the version
(`holdfast version`), the exact request and response, and whether it
reproduces on a fresh data directory. For a feature, describe the problem
before the solution.

Security problems are reported privately: see [`SECURITY.md`](SECURITY.md).

## Releases

Maintainers cut releases as described in [`docs/releasing.md`](docs/releasing.md).

## Conduct

Participation is governed by the [Code of Conduct](CODE_OF_CONDUCT.md).
