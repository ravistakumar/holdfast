# Changelog

All notable changes to Holdfast are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/). Before 1.0, a minor version may
change the API; the log format stays readable by every later version.

## [Unreleased]

First public release, not yet tagged.

### Added

- Durable memory, versioned state documents, an event log and entities for
  AI agents, in one Go binary with no dependencies outside the standard
  library. Each namespace is an append-only, checksummed log; everything
  else is derived from it.
- 25 operations, defined once and served over HTTP (`/v1/<operation>`), MCP
  (Streamable HTTP at `/mcp`, and stdio) and the CLI, with generated
  reference documentation and typed Python and TypeScript clients.
- Hybrid search: BM25 keyword search and vector search, fused, with metadata
  filters. Pluggable embedders (a built-in hashing embedder that needs no
  network, or any OpenAI-compatible endpoint).
- Time travel: read any namespace as of an earlier sequence number or time;
  `state_history` and `log_read` for audit.
- Snapshots, compaction and optional retention, so restart time and disk use
  stay bounded.
- Crash recovery that cuts off only a write it can prove was never
  acknowledged, and refuses to start on any other damage.
- API keys, an origin check against browser-based attacks, Prometheus
  metrics and health probes.

### Performance

- Concurrent writers share one fsync (group commit). With fsync on every
  write, 32 concurrent writers went from about 4 ms to 0.27 ms per
  acknowledged write on the iMac measured; a single writer is unchanged.
- Keyword and filtered search ask the filter once per document and keep only
  the top results in a heap: hybrid search over 50,000 memories went from
  about 22 ms to 10 ms with identical results (6 ms at commit
  f398be3; see docs/benchmarks.md).
- From 20,000 vectors per namespace, vector search uses a clustered index
  that reads only the clusters that can hold the nearest vectors. It is exact
  where vectors cluster and on filtered searches; on unclustered data it
  finds about 97% of the true nearest ten. `HOLDFAST_VECTOR_INDEX=exact`
  turns it off. See ARCHITECTURE.md for how these were measured.
