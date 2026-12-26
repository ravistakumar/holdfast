# How this was built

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

[ARCHITECTURE.md](../ARCHITECTURE.md) gives the reasons and the trade-offs.

How it is tested:

- **A replay test.** State changes only through the log, and
  `TestReplayReproducesLiveState` fails unless state rebuilt from the log is
  exactly the state the live engine had ([`AGENTS.md`](../AGENTS.md)).
- **Executed documentation.** `make e2e` starts the real binary, runs the
  README's quick-start requests, its Python and TypeScript examples and the
  MCP example's requests exactly as printed and the agent guide's code with
  only the server address changed, kills the server in the middle of writing
  and restarts it on the same data.
- **Fuzzed parsers** for the log, snapshots and filters, and the crash demo
  in the README runs as a test on every `make check`.
- **Reproducible numbers.** `make bench` reruns the benchmarks, and
  [docs/benchmarks.md](benchmarks.md) says how far to trust them.

It is still a `v0`: [what is not there yet](limits.md) lists its
edges.
