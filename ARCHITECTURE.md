# Architecture

This document explains the decisions behind Holdfast: what was chosen, what it
costs, and how the single-node engine in this repository grows into a
horizontally scaled and managed service. It is meant to be read in ten
minutes. The code is the detail; package comments say more.

## What Holdfast is for

A long-running agent has four kinds of data, and today they usually live in
four systems: things it should recall by meaning (a vector database), things
with a current value (a document store), things that happened (an event log
or a pile of tool-call records), and the people and things all of those refer
to (ad hoc). The systems do not share transactions, ordering or a notion of
time, so "what did the agent know when it made that call?" has no answer.

Holdfast stores all four in one place, under one ordering, behind one API.

## The decisions

### 1. The log is the truth

Each namespace is one append-only log of JSON records. A record is the
complete new image of what changed (a memory with its vector, a state
document, an event, an entity), stamped with a sequence number, a commit time
and the author. Everything you can query (the vector index, the keyword
index, state documents, the timeline, entities) is a deterministic function
of that log, held in memory and rebuilt from the log when needed.

Writes follow three rules, in order: **resolve** everything non-deterministic
first (the clock, generated IDs, embeddings), **log** the result, then
**apply** it to the in-memory state. Before a record is logged it is decoded
again from the very bytes about to be written, by the code recovery uses. A
record that cannot be read back is therefore refused while it still can be,
and what the live path applies is exactly what a restart would read, so a
replica or a restarted server cannot drift from the original.

One mechanism then provides five features:

| Feature | How the log provides it |
|---|---|
| Crash recovery | Replay the log. A write a crash cut short fails its checksum and is cut off; other damage is reported, never cut. |
| Time travel (`as_of`) | Load the newest snapshot before the point and replay the log from there to it. |
| Audit trail | The log *is* the history, with an author on every record. |
| Change feed (`log_read`) | Read the log from a sequence number. |
| Replication (planned) | Ship the log; a follower applies it with the same code. |

**Telling a crash from damage.** A record that fails its checksum at the end
of a log is usually a write that a crash interrupted, and cutting it off is
correct. The same bad checksum in the middle of stored data is something else
(a failing disk, a bad copy), and cutting there would silently discard every
acknowledged record after it. The log can tell the two apart because each
record's frame notes whether it was written when everything before it was
known to be flushed. A bad record followed by an intact record of that kind
cannot be an interrupted write, so the namespace refuses to open and says
where the damage is and how to restore or truncate; nothing is modified. With
`fsync=always` every group of writes is flushed before the next group is
written (see "Group commit" below), so this covers every acknowledged write
except those in the final group. With `interval` or `never` there are fewer
flush points, or none, and recovery falls back to cutting at the first bad
record after the last one. Bytes that recovery does cut are first copied to a
`.torn` file beside the log.

**Group commit.** With `fsync=always` a write is acknowledged only once it
is on disk, but concurrent writers share the flush. A writer stages its
records under the namespace's write lock, hands them to the log's queue,
applies them to the in-memory state, releases the lock, and then waits for a
flush that covers them. The first waiter to find no flush running becomes
the leader: it writes everything queued with one write call and flushes it
with one fsync, then wakes the others; writers that arrived meanwhile queue
behind it and are covered by the next flush. One writer still pays one flush
per write; 32 concurrent writers pay about one fifteenth of that each (see
Numbers). A group is written only after the previous flush has finished, so
its first record can always vouch for everything before it, as above.

The price is a short window in which a write is readable but not yet
durable: from the moment it is applied until its flush completes (a few
milliseconds). An acknowledged write is never lost. A write that another
reader already saw can be lost if the machine crashes inside that window,
but its writer was never told it succeeded and will retry. If a flush fails,
the namespace stops taking writes until a restart, because what it serves may
then include writes the log does not hold; the restart replays what the log
really holds. This is the same trade as MongoDB's default `local` read
concern.

**What it costs.** Live data must fit in memory. Opening a namespace costs
what it holds now plus the records written since its last snapshot (below),
not its whole history. By default history is kept forever, so logs grow
without bound and a "deleted" value is still in the log; with retention set,
compaction bounds both.

### Snapshots and compaction

**What a snapshot is.** A snapshot is a file in the namespace's directory,
`snap-<seq>.hfs` (seq zero-padded to 20 digits), that holds the state
after record `seq`. That state is everything `applyImage` builds: the vector
space binding, every live memory with its vector, every state key with its
retained history (tombstones included), the event timeline, entities, merge
redirects and the name index. It does not hold the vector index or the
keyword index. Those are rebuilt from the memories, and their results do not
depend on insertion order. The file is an 8-byte magic
(`HFSNAP\x00\x00\x01`, last byte the format version), a header line
(`seq`, `ts`, `created_at`, the CRC-32C of record `seq` as it is in the log,
and the `state_history` cap that shaped it), one JSON line per item (the same
image types the log uses, decoded by the same `decodeImage` checks), and a
trailer with the item count and a SHA-256 of everything before it.

A snapshot is a cache of the log, never a second source of truth that can
disagree with it. It is **ignored, with a warning, and the namespace replays
from the log instead** when:

- it is truncated, its checksum fails or a line fails to decode;
- its format version or `state_history` cap differs from this process;
- its `seq` is beyond the end of the log (the log tail it covered was cut off
  as an interrupted write);
- the log still holds record `seq` and that record's CRC differs from the
  one in the header (the snapshot belongs to some other history).

**Writing one atomically.** Hold off writers (not readers), flush the log so
that a snapshot never covers records that could still be lost, and encode
the state, which then reflects exactly record `seq`. Writers go on while the
file is written: `snap-<seq>.hfs.tmp`, fsync it, rename it to
`snap-<seq>.hfs`, fsync the directory (`syncDir`). A leftover `.tmp` file is
deleted on open. A snapshot is written every `--snapshot-every` records
(default 10,000; `off` turns snapshots off), in the background, one at a time per
namespace, and at clean shutdown when records were written after the last
one. Right after a periodic or `namespace_compact` snapshot at `seq` the log
is rotated, so a segment starts at record `seq+1`. Segment boundaries then match snapshots, which is what lets
compaction drop exactly what is older than its horizon, even in a namespace
that writes too little to ever fill a 64 MiB segment.

**Opening.** Pick the newest snapshot that is valid by the rules above, load
it (decoding its items in parallel, then inserting them in file order), and
replay only the records after it. Closed segments before that point
are no longer read and checksummed on open; their record counts follow from
the segment file names, and they are checked when something reads them (time
travel, `log_read`). Without that change, opening would still read the whole
log even when its state comes from a snapshot. `internal/wal` keeps sole
authority over torn writes: snapshot code never truncates, rewrites or skips
log bytes (rule 8). A snapshot ahead of the log is ignored, not used to judge
the log. An unusable snapshot is deleted while the log is still whole (it is
a cache); once compaction has run it is left in place for the operator.

**Compaction and the retention horizon.** Two settings, both engine-wide:
`--retain-for` (a duration such as `720h` or `30d`) and `--retain-records`
(a count). The default for both is `all`: nothing is ever dropped, and time
travel and `log_read` behave exactly as today. When either is set, the
*base* is the newest snapshot that is old enough for both: its commit time is
at or before now minus `retain-for`, and its `seq` is at or before the
latest `seq` minus `retain-records`. After each snapshot, compaction:

1. drops every segment that ends at or before the base, deleting oldest
   first and then fsyncing the directory. A crash at any point leaves a
   contiguous log suffix plus a valid base, which opens.
2. deletes every snapshot older than the base. At most three are kept:
   the base, the oldest newer one (the next base), and the newest. Without
   retention, the newest two are kept.

Segments are deleted whole and never rewritten. The live segment is never
deleted. The disk used is about the live state times three, plus the log
written over one to two retention windows.

The **horizon** is the base's `seq` and commit time, or the first record when
nothing has been compacted. `namespace_stats` reports it as `oldest_seq` and
`oldest_time`, along with `snapshot_seq`.

- **Time travel before the horizon** fails with `invalid_argument`:
  *"as_of_seq 120 is before the oldest point namespace "agent" keeps (seq
  40000, 2026-11-05T09:00:00Z); history older than that was removed by
  compaction (this server keeps history of the last 720h0m0s). Read a later
  point, or the present."*, with `oldest_seq` and `oldest_time` in `details`. It never returns
  a wrong answer. One exception stays correct: `as_of` before the
  namespace's first record still reads as empty.
- **Time travel at or after the horizon** loads the newest snapshot at or
  before the requested point (base or newer) and replays from it, so it too
  costs time proportional to the distance from that snapshot.
- **`log_read` with `after_seq` before the first retained record** fails with
  `invalid_argument`, with that record's seq as `oldest_seq` in `details`,
  and says how to resynchronize: read the present state, which reports the
  seq it reflects, then follow the log from there. It does not skip ahead silently. A change feed that misses records
  without being told about it is worse than one that stops.

A namespace whose log starts after record 1 and has no valid snapshot
covering the gap refuses to open, with an error that names the files. This
is the same treatment as other damage. Once compaction has run, the base
snapshot is the only copy of the history before it. That is the one sense in
which a snapshot stops being "just a cache", and it is why two snapshots are
kept: if the base is lost and a newer valid snapshot exists, the namespace
opens from that one. It loses time travel back to the base, and it says so.

**Physical deletion.** Once compaction has passed it, a deleted memory or
state document is gone from Holdfast's files: its records were in the
dropped segments, and the snapshots that held it were deleted
(`TestDeletedDataIsPhysicallyRemoved`, and the same check against the real
binary in `scripts/e2e.py`). A state delete also drops the key's earlier
versions from `state_history`, so they are not carried into newer
snapshots. Bytes may remain on the device until the filesystem reuses them,
in `.torn` files kept by crash recovery, and in backups. With the default
`retain=all`, nothing is dropped, so deletion stays logical. A deleted
namespace is removed at once.

**What did not change.** The log format (rule 7): old logs open, a log
without snapshots replays from record 1, and snapshots are new files beside
the log, not new record types. `engine/` learns no transport. The settings
are server flags (`--snapshot-every`, `--retain-for`, `--retain-records`) and
`Options` fields. `namespace_stats` reports `snapshot_seq`, `oldest_seq` and
`oldest_time`, and the admin operation `namespace_compact` snapshots and
compacts on demand. One behaviour did change, for old logs too since replay
applies it: a state delete erases the key's earlier versions from
`state_history` (they stay readable with `as_of` until compacted).

**Tested by** `TestReplayReproducesLiveState` (live state = whole-log replay =
snapshot plus tail, compared through every read and through the exact
internal state), `TestUnusableSnapshotIsIgnored` (truncated, empty,
corrupted, other format, other history bound, ahead of the log, from another
history), `TestCrashWhileSnapshottingOrCompacting` (the files as they are at
each step, reopened), `TestReadsBeforeTheHorizon`, `TestLostBaseSnapshot`,
and the kill -9 rounds in `scripts/e2e.py`.

### 2. The namespace is the unit of everything

A namespace is an isolated set of memories, state, events and entities: one
per agent, user, project or tenant. It is also, deliberately, the unit of
consistency (writes within a namespace are totally ordered), of storage (its
own directory and log), of loading (opened on first use) and of deletion.

There are no operations that span namespaces. That restriction is what makes
scaling out simple later: a namespace can be placed on any node, moved by
shipping its log, and put to sleep when idle, without distributed
transactions. It is the same bet that per-tenant databases make.

### 3. One registry of operations, three transports

Every operation is defined once, in `api/ops.go`: a name, documentation
written for a model reading a tool list, and a typed handler. From that one
definition come the HTTP endpoint, the MCP tool, the CLI command and its
flags, the JSON Schemas, the OpenAPI document and `docs/api.md` (a test fails
if the reference is stale). Adding an operation is one entry; nothing else
needs to be kept in step.

The API is deliberately plain so that it is predictable for people and for
models: every call is `POST /v1/<noun_verb>` with a JSON object; input is
strict (an unknown field is an error naming the likely intended field); errors
have one shape and a small closed set of codes.

### 4. Go, and nothing but the standard library

Holdfast is written in Go and has **no dependencies**: `go.mod` lists none.

- **Why Go and not Rust.** Rust gives tighter control of memory and latency,
  and is the right tool for the hot inner loops of a storage engine at scale.
  But this project's early risk is not nanoseconds, it is whether the model
  and API are right, and whether people can contribute. Go compiles in
  seconds, reads easily, has an excellent standard library for exactly this
  shape of program (HTTP, JSON, concurrency, cross-compilation), and has the
  track record for infrastructure that is operated by its users (Kubernetes,
  etcd, Prometheus, CockroachDB). The parts where Rust or SIMD would pay sit
  behind small interfaces (`vector.Index`, `embed.Embedder`) and can be
  replaced without touching the rest.
- **Why not TypeScript.** A database wants threads, predictable memory, and a
  single file to deploy. Clients, not the engine, belong in TypeScript.
- **Why no dependencies.** The write-ahead log, BM25 index, vector index,
  filter language, schema generator, MCP server and metrics are each a few
  hundred lines and written here. In exchange: one static binary, a container
  image with nothing in it but that binary, builds that need no network,
  nothing to audit but this repository, and an engine that can be embedded in
  another Go program as a library. Dependencies will come when they earn their
  place (an approximate-nearest-neighbour index is a likely first).

### 5. Simple things first

Where a simple structure is correct and fast enough for the first users, it
was chosen, behind an interface so it can be replaced:

- **Vectors**: an inverted-file index (`vector.IVF`) with no tuning knobs.
  Below 20,000 vectors in a namespace, a search scans them all and is exact
  (about 0.7 ms at 10,000). From 20,000, the index splits the vectors into
  clusters with k-means, learned at the first search and relearned when the
  count doubles or halves. A search reads clusters nearest first, and stops
  when no remaining cluster can hold a better vector: each cluster knows its
  angular radius, so the triangle inequality on the sphere bounds the best
  score inside it. Where vectors cluster, as embeddings of varied texts do,
  results are therefore exact and only a few percent of the vectors are
  read. Where they do not, a search stops after reading half of them and the
  result is approximate. Filtered searches have no such budget and stay
  exact. The filter is asked only about a vector good enough to enter the
  top k. The clustering depends only on the set of vectors, so a restart
  answers the same way. `HOLDFAST_VECTOR_INDEX=exact` turns it off. HNSW
  would be faster on very large namespaces, at the price of more memory, a
  graph that depends on insertion order, and recall that suffers under
  filters; it can slot in behind `vector.Index`.
- **Search ranking**: Reciprocal Rank Fusion of the vector and keyword (BM25)
  rankings. It needs no tuning and no score calibration between the two.
- **Embeddings**: a built-in hashing embedder so that search works with no
  model and no network, plus a client for any OpenAI-compatible API for real
  semantic recall. Each namespace records which embedder produced its vectors
  and refuses to mix vector spaces; `namespace_reembed` migrates.
- **Entity resolution**: deterministic matching on normalized names and
  aliases. Lookalikes are returned as candidates, never merged silently; a
  merge is an explicit, logged operation. Model-assisted resolution can be
  layered on top without changing stored data. Finding lookalikes compares
  trigrams of the new name with every name of the same type; an index over
  those trigrams is the obvious next step.
- **Concurrency**: one writer at a time per namespace; readers never wait for
  a disk flush. Namespaces are independent of each other.

## Layout

```
cmd/holdfast/     the binary: serve, mcp, ops, and one command per operation
server/           HTTP transport: routing, authentication, origin checks, metrics
mcp/              MCP transport: Streamable HTTP and stdio, tools only
client/           Go client for the HTTP API
api/              the operation registry, schemas, and the policy hooks
engine/           the storage engine: namespaces, log, state machine, queries
embed/            embedders: hash (built in) and OpenAI-compatible
internal/wal/     segmented, checksummed write-ahead log
internal/vector/  vector index interface, exact scan (Flat) and clustered index (IVF)
internal/textindex/  BM25 keyword index
internal/filter/  the metadata filter language
docs/             api.md (generated) and the agent guide
examples/         quick start, client examples, MCP configuration
scripts/e2e.py    runs the built binary and the documentation's commands end to end
```

Dependencies point downward only. `engine` knows nothing about HTTP, MCP or
users; `api` knows nothing about transports; the transports hold no state.

## Engine, control plane and UI are separate

The engine is a library with a single-binary server around it. It has no
knowledge of accounts, billing, provisioning or dashboards, and it never will.

A management UI or a control plane is a separate program that uses what the
engine already exposes:

- the same HTTP API as everyone else, including `/v1/operations` for
  discovery, `namespace_list` and `namespace_stats` for inventory, and
  `log_read` as a change feed;
- `/metrics`, `/healthz` and `/readyz` for operations;
- the extension interfaces below, for policy.

Nothing in this repository needs to change for either to exist, which is the
test of the separation.

## Extension points

These interfaces are where features for larger deployments attach. Each has a
permissive default, so the open-source server is complete without any of them.

| Interface | Default | What plugs in here |
|---|---|---|
| `server.Authenticator` | none, or static API keys | SSO: validate an OIDC or SAML token, return a principal with groups |
| `api.Authorizer` | allow everything | Role-based and per-namespace permissions, tenant isolation |
| `api.AuditSink` | none | Tamper-evident audit logs, SIEM export |
| `api.Meter` | Prometheus metrics | Usage metering, quotas, billing |
| `server.Options.Middleware` | none | Rate limiting, tracing, request logging |
| `embed.Embedder` | hash, OpenAI-compatible | Managed or in-process embedding models |
| `vector.Index` | clustered index, exact below 20,000 vectors | Graph indexes (HNSW), disk-based indexes, hardware acceleration |

Every operation passes through `api.Service.Call`, which is the single place
that resolves the namespace, authorizes, runs, and reports to the meters and
the audit sink. The authenticated principal is also recorded as the author of
each log record, so who-changed-what is part of the data, not a side log.

## From one node to a managed service

The engine today is one process that owns a data directory. The path from
there is a sequence of steps that each stand on their own:

1. **Snapshots and compaction** (done). The derived state is written next to
   the log every 10,000 records and at shutdown, and with retention set,
   whole log segments older than the window are deleted. Startup costs the
   live state plus recent changes, disk use is bounded, and deletion becomes
   physical once compaction passes it. Time travel reaches back as far as the
   retention window. A snapshot plus the segments after it is also exactly
   what the next steps ship to a follower or to object storage.
2. **Log shipping and read replicas.** A follower tails a namespace's log
   (`log_read` is already this feed) and applies it with the same code.
   Gives read scaling, hot standby, and online backup with point-in-time
   restore.
3. **Routing and placement.** A stateless router maps each namespace to the
   node that owns it. Because no operation spans namespaces, this is routing,
   not distributed transactions. Moving a namespace is: ship its log, switch
   the route.
4. **The log in object storage.** Closed log segments are immutable, so they
   can live in S3-compatible storage. Nodes become caches of namespaces:
   an idle namespace is dropped from memory and reloaded on its next request.
   Most agents are idle most of the time, and this is what makes hosting many
   small tenants economical.
5. **Automatic failover.** Leader election per namespace group, on top of
   replication.

The managed service is these steps operated for you, plus the things that are
only worth building once for everyone: provisioning and a console (the
separate control plane), SSO, permissions, audit export and metering (the
extension points), managed embedding models, backups, and an SLA. The
open-source engine is the same engine; the service's value is in running it,
not in withholding it.

### Licensing

The core is Apache-2.0 and stays Apache-2.0: storage, search, every
operation, both transports, and the extension interfaces. Paid features will
be implementations of those interfaces and the control plane, shipped
separately. The intent is to never need a licence change to protect the
business, because the hosted service competes on operations and the
enterprise features were never in the core to begin with.

## Known limitations

Stated plainly, so that nobody finds them the hard way:

- **Durability scope.** With the default `fsync=always`, an acknowledged write
  is on disk, and so are the directory entries of a namespace that was
  created or deleted. A single call that writes several records (a memory
  together with a newly created entity) is durable as a prefix: after a crash
  you may find the entity without the memory, never the reverse, and never a
  half-written record. A write is readable a few milliseconds before it is
  durable (see "Group commit"): a crash in that window can take away a write
  that readers saw but whose writer was never acknowledged.
- **Damage is detected, not repaired.** See "Telling a crash from damage"
  above. There is no repair command: the error says what to do, and doing it
  is manual. Damage inside the very last group of writes of a log cannot be
  told from an interrupted write and is cut off.
- **History is kept forever by default.** Snapshots bound startup time
  always, but logs only shrink when retention is set (`--retain-for`,
  `--retain-records`). Retention is one setting for the whole server, not
  per namespace. Compaction deletes whole segments, so a deleted value
  leaves the disk only once the rest of its segment is past the bound too;
  segments are rotated at every snapshot to keep that lag to one snapshot
  interval.
- **Snapshots cost a pause for writers.** Encoding a snapshot holds off
  writes to that namespace (not reads): about 60 ms at 10,000 memories and
  0.23 s at 50,000, every 10,000 records. Closed log segments older than the
  snapshot are not checksummed at open, only when time travel or `log_read`
  first reads them, so damage there is reported then.
- **A snapshot is not verified against a full replay.** It is checked for
  integrity and against the log record it ends at, but nothing re-derives it
  from the log in the background to prove they agree. Once compaction has
  run, the base snapshot is the only copy of the history before it: back it
  up with the log.
- **Memory.** A namespace in use is fully in memory, including its vectors
  (4 bytes per dimension per memory). Idle namespaces are not yet unloaded.
- **Throughput.** Writes to one namespace are staged one at a time, and a
  single writer waits for a disk flush per write (about 4 ms on the iMac
  used for the measurements below; server-grade SSDs are usually much
  faster). Concurrent writers share flushes (group commit), and different
  namespaces write in parallel. A client with many records to write at once
  should still send them in one call.
- **Filters are scans.** Metadata filters and state filters are evaluated per
  record; there are no secondary indexes. Vector search asks the filter only
  about candidates good enough to rank, but keyword search asks about every
  document that matches a query term.
- **Vector search can be approximate.** In a namespace of 20,000 vectors or
  more whose vectors do not form clusters, an unfiltered search reads half
  of them and finds about 97% of the true nearest ten (measured on random
  data at 50,000; 99.7% on the hash embedder's vectors). Where vectors
  cluster it is exact. `HOLDFAST_VECTOR_INDEX=exact` makes every search
  exact. The first search after a namespace reaches 20,000 vectors, or
  doubles since, pays for learning the clustering: about 0.36 s at 50,000
  vectors of 256 dimensions.
- **Similar-name lookups are scans.** `entity_resolve` of a name that does not
  exist yet, and `entity_list`, look at every entity of the type (see the
  numbers below). Exact name and alias lookups do not.
- **Numbers in metadata and attributes are doubles.** Memory metadata and
  entity attributes are decoded so that they can be filtered and merged, and
  integers beyond 2^53 lose precision there. State values and event payloads
  are stored byte for byte.
- **Search has no relevance cutoff by default.** It returns the nearest
  memories however far away they are; callers choose a cutoff
  (`min_similarity`) that suits their embedder.
- **Access control is coarse.** Static API keys with full access.
- **Platforms.** Developed and tested on macOS and Linux. Windows builds, and
  its file locking is implemented, but the test suite has not been run there.
- **MCP 2026-07-28.** The stateless revision is implemented from the
  specification text and tested against itself, not yet against an
  independent client of that revision. The earlier revisions use the same
  code path and the handshake every current client speaks.

## Numbers

Measured with the benchmarks in `engine/bench_test.go` on an Apple M4 iMac,
one calling goroutine, the built-in 256-dimension hash embedder, synthetic
20-word memories, at commit f398be3 on 2026-12-06 with the machine idle; each
is the middle of three runs. They are a sanity check, not a benchmark suite.
[docs/benchmarks.md](docs/benchmarks.md) gives the exact commands, the data
and the caveats; `make bench` reruns them on your own hardware.

| Operation | Time |
|---|---|
| `memory_add`, without the disk flush | 31 µs |
| `memory_add`, with `fsync=always`, one writer | 3.9 ms (the flush) |
| `memory_add`, with `fsync=always`, 8 / 32 concurrent writers | 0.99 ms / 0.26 ms per write |
| `state_put` / `state_get`, without the disk flush | 5.7 µs / 0.17 µs |
| `event_append`, without the disk flush | 10 µs |
| `memory_search` hybrid over 1,000 / 10,000 / 50,000 memories | 0.17 ms / 1.5 ms / 6.0 ms |
| `memory_search` vector only over 1,000 / 10,000 / 50,000 memories | 0.07 ms / 0.67 ms / 1.7 ms |
| `memory_search` hybrid with a metadata filter, 1,000 / 10,000 / 50,000 | 0.21 ms / 2.0 ms / 18 ms |
| Opening a namespace of 10,000 / 50,000 memories: replaying the log | 0.11 s / 0.61 s |
| Opening it from a snapshot / a snapshot and 1,000 later records | 0.04 s / 0.05 s (10,000); 0.24 s / 0.25 s (50,000) |
| Opening 10,000 memories with 100,000 records of history: log / snapshot | 1.2 s / 0.04 s |
| Writing a snapshot of 10,000 / 50,000 memories (writers wait for part of it) | 59 ms / 0.23 s |
| `entity_resolve` of an unknown name among 1,000 / 10,000 / 50,000 entities | 0.13 ms / 2.3 ms / 13 ms |
| `entity_list`, one page of 1,000 / 10,000 / 50,000 entities | 0.27 ms / 3.2 ms / 19 ms |
| Learning the vector clustering at 50,000 vectors (first search) | 0.36 s |
