# What is not there yet

Holdfast is a foundation, and it is better to know its edges before you build
on it:

- **Single node.** One process owns a data directory. No replication or failover yet.
- **Memory-bound.** A namespace in use is held in RAM, indexes included. Opening one loads its latest snapshot and replays the records after it (about 0.04 s per 10,000 memories, however long the history). Idle namespaces are not unloaded yet.
- **History is kept forever by default.** Without `HOLDFAST_RETAIN_FOR` or `HOLDFAST_RETAIN_RECORDS` logs only grow, and deleted data stays in the log until its namespace is deleted. Retention is one setting for the whole server, not per namespace, and compaction deletes whole log files, so a deletion becomes physical only once everything else in its file is older than the retention bound too.
- **Deleting is not forgetting, by design.** `memory_delete` and `state_delete` stop a value from being returned, but any client that can read the namespace, including an agent over MCP with the default `core` tools, can still read it as it was with `as_of`. To remove a value from the history for good, an operator runs `log_purge` with its ID or key ([docs/running.md](running.md#removing-a-value-for-good)); retention and deleting the namespace remove history wholesale. See [SECURITY.md](../SECURITY.md).
- **Vector search can be approximate at scale.** Below 20,000 vectors per namespace every search is exact. Above that, a clustered index is exact where vectors cluster and finds about 97% of the true nearest ten where they do not (filtered searches stay exact); `HOLDFAST_VECTOR_INDEX=exact` turns it off. It is in memory and not built for hundreds of millions of vectors.
- **Similar-name lookups are scans too.** Resolving an entity by its exact name or an alias is a hash lookup, but reporting lookalikes compares a new name with every name of that type (about 2 ms at 10,000 entities).
- **No repair tool.** A damaged log is reported precisely, but acting on the report is manual.
- **Search returns the nearest memories, even weak ones.** Use `min_similarity`, or the `vector_score` and `text_score` on each hit, to cut off.
- **Simple access control.** API keys, all with full access. The seams for SSO, per-namespace permissions and audit export exist but are not filled in (see the [README](../README.md#open-source-and-the-plan-for-a-hosted-version)).
- **Unverified corners.** On Windows the test suite passes in CI (an experimental job, so a failure there does not fail the build), but Holdfast has not otherwise been run there; macOS and Linux are where it has been used. The newest MCP revision (2026-07-28) is implemented from the specification and has not been tested against another implementation of it.
