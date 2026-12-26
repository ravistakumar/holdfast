# Changelog

All notable changes to Holdfast are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/). Before 1.0, a minor version may
change the API; the log format stays readable by every later version.

## [Unreleased]

### Added

- `log_purge`, an admin operation: removes the values of named memories,
  state documents, events or entities from the whole history of a
  namespace, for erasure requests and leaked secrets. A memory or document
  that still exists is deleted; every earlier log record of the items is
  replaced by a stub (same `seq`, `ts` and op, with `purged: true` and only
  IDs, keys, versions and times); snapshots are rewritten, files of
  incomplete writes deleted, and cached time-travel views dropped. A
  `history.purge` record with the targets and a `reason` stays in the log as
  the audit trail. A crash at any point leaves either no purge or one that
  the next open finishes. `namespace_stats` reports `purges`, and memories,
  documents, events and entities carry `purged` when they are stubs.
  Entities that were merged are purged together: a purge that names part
  of a merged family is refused with `failed_precondition` and lists the
  IDs to add, because a merge copies names and attributes into the survivor
  in a way that cannot be told apart afterwards.
  **A namespace that has been purged cannot be opened by Holdfast 0.1.0.**
  Logs written by 0.1.0 still open unchanged. See docs/design/purge.md.
- `HOLDFAST_MAX_NAMESPACES` (`--max-namespaces`, default 10,000; `none` for
  no limit): the most namespaces a data directory may hold. A write that
  would create one more is refused with `failed_precondition` and a message
  that says how to make room. Namespaces that already exist keep working,
  even above a lowered limit. Each namespace in use keeps a file open, so
  this also stops a client from exhausting the server's file descriptors.
  In the Go `engine` package it is `Options.MaxNamespaces` (zero, the
  default there, means no limit).

### Changed

- The README is shorter: one sentence, the demo film with a sharper copy
  (`docs/demo.mp4`), the install and a first run. The details moved to
  pages in `docs/`.
- The documentation now says plainly that time travel showing deleted
  values is intended: an agent that can read a namespace, including over
  MCP with the default `core` tools, can read a deleted value with `as_of`.
  README, SECURITY.md and the agent guide describe what removes it:
  `log_purge`, retention, deleting the namespace.

### Fixed

- A log segment file whose name is out of sequence (for example
  `18446744073709551615.wal` next to the first segment), repeats another's
  index, or lies beyond any index a log can reach is now refused when the
  namespace opens, with an error that names the file. Before, such a log
  opened with a wrong record count and the damage showed only when the
  records were read; a record index could also wrap around. Logs that
  Holdfast wrote open as before; a log written by 0.1.0 is now part of the
  test suite.

## [0.1.0] - 2026-12-06

The first public release.

### Added

- Durable memory, versioned state documents, an event log and entities for
  AI agents, in one Go binary with no dependencies outside the standard
  library. Each namespace is an append-only, checksummed log; everything
  else is derived from it.
- 25 operations, defined once and served over HTTP (`/v1/<operation>`), MCP
  (Streamable HTTP at `/mcp`, and stdio with `holdfast mcp`) and the CLI,
  with generated reference documentation. MCP offers a small `core` tool set
  by default; `all` and `admin` are opt-in, and `HOLDFAST_MCP_TOOLS` is the
  ceiling for every connection.
- Typed clients: Go (`client` package, and the `engine` package to embed
  Holdfast in a program), Python (`holdfast-sdk`, Python 3.9+) and
  TypeScript (`holdfast-sdk`, Node 20+ and any runtime with `fetch`), the
  last two generated from the same operation registry as the server.
- Hybrid search: BM25 keyword search and vector search, fused, with metadata
  filters. Pluggable embedders (a built-in hashing embedder that needs no
  network, or any OpenAI-compatible endpoint).
- Time travel: read any namespace as of an earlier sequence number or time;
  `state_history` and `log_read` for audit.
- Snapshots, compaction and optional retention, so restart time and disk use
  stay bounded.
- Crash recovery that cuts off only a write it can prove was never
  acknowledged, and refuses to start on any other damage.
- Concurrent writers share one fsync (group commit). From 20,000 vectors in
  a namespace, vector search uses a clustered index that is exact where
  vectors cluster and on filtered searches, and approximate otherwise
  (about 97% of the true nearest ten on unclustered data);
  `HOLDFAST_VECTOR_INDEX=exact` turns it off.
- A Docker image (distroless, non-root) and a Docker Compose file that
  publishes the port to localhost only. Prebuilt binaries for Linux and
  macOS (amd64 and arm64) with SHA-256 checksums.
- Measured numbers, and how to reproduce them with `make bench`, in
  docs/benchmarks.md.

### Security

- API keys (`HOLDFAST_API_KEYS`, named so that the log records who changed
  what), compared in constant time and never logged, and accepted only from
  the environment: a key on the command line is refused.
- An origin check that stops web pages, including by DNS rebinding, from
  driving a local server; Prometheus metrics and health probes.
- Every request is bounded (body, text, document, metadata, embedding width,
  batch, result count, `context_get` keys, filter size and nesting), and
  slow clients are timed out.
- The Python and TypeScript clients refuse HTTP redirects, so an API key is
  only ever sent to the URL it was given. Credentials in an embedder URL or
  in its error messages are removed before anything is logged.
- Log, snapshot and filter parsers are fuzzed. SECURITY.md describes the
  trust model, the limits, and how to report a vulnerability privately.
