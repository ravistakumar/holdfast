# Operating it

Security, history, backups and damage. The settings are in the [README](../README.md#settings), and
day-to-day use is in [running.md](running.md).

**Security.** Without `HOLDFAST_API_KEYS`, anyone who can reach the port can
read and change everything, which is why the defaults only listen on
localhost. Set keys before exposing the port, and put TLS in front (a reverse
proxy or your platform's load balancer). Requests from web pages are refused
unless their origin is allow-listed. See [`SECURITY.md`](../SECURITY.md).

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
[ARCHITECTURE.md](../ARCHITECTURE.md#snapshots-and-compaction).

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
