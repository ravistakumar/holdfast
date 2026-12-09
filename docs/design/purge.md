# Design: purging a value from the history

Status: **approved, being built.** The user answered the four questions this
proposal ended with (see [Decisions](#decisions)). The sections below are the
design as it is being built, including the calls made while building it,
which are marked as such.

## Why

Deleting a memory or a state document stops it from being returned, but the
log keeps every earlier record. Any client that can read the namespace,
including an agent using the default MCP `core` tools, can still read the
value with `as_of`. That is intended: the history is the record of what
happened. But people will store things they later must remove for good, such
as a pasted secret, personal data under an erasure request, or a poisoned
memory. Until now there were only two ways to remove one value:

- **Retention** deletes whole log files once they are older than the bound,
  for every namespace at once.
- **Deleting the namespace** removes everything in it.

A purge removes one item's values from the history and leaves everything
else readable.

## Goals

- Remove the content of one item (a memory, a state document, an event or an
  entity) from every place Holdfast keeps it. Those places are the log
  records, snapshots, the in-memory state and its history, the time-travel
  cache, the vector and keyword indexes, and the `.torn` files crash
  recovery sets aside.
- Keep the shape of the history. Sequence numbers don't move and other items
  are untouched. Time travel and `log_read` keep working. At a point before
  the purge they show the item as purged rather than missing, so later
  records that refer to it (an update, a delete, an entity merge) still
  replay.
- Make the purge crash-safe and idempotent. A purge interrupted at any point
  either finishes when the namespace next opens or has done nothing visible.
- Leave an audit trail: what was purged, when, and by which request. Never
  the content.

## Non-goals

- Overwriting freed disk blocks, or reaching backups and copies outside the
  data directory. The documentation keeps saying to use an encrypted volume
  for erasure you can prove.
- Purging by filter ("every memory that mentions X"). Purge takes explicit
  IDs and keys; a caller can search first.
- Offering purge to agents. It is an operator action.

## Approaches considered

**A. Redact the records in place (chosen).**

1. Write a purge record through the normal write path.
2. Rewrite each closed log segment that holds one of the item's records,
   replacing those records with redaction stubs.
3. Rewrite the snapshots that could contain the item.

This is precise and needs no change to how ordinary writes are stored. Its
cost is a new, narrow kind of log rewrite.

**B. Crypto-shredding.** Encrypt every value with a per-item key kept in a
separate key file, and purge by deleting the key. It never touches the log,
but every record type changes format. It needs key management and slows
every write. It also cannot help logs already written by 0.1.0, which hold
plaintext. Rejected.

**C. Cut the namespace's history.** Snapshot the current state, then drop
every log segment before it, like `namespace_compact` with a horizon of
"now" for one namespace. No format change, and it reuses existing code. But
it removes all of that namespace's history, not one value. It is not a
purge, and the user decided against shipping it as an interim.

## Decisions

The user's answers to the proposal's questions:

1. **Rule 8.** One exception, for a single redact operation (`wal.Redact`)
   only. AGENTS.md says so in rule 8.
2. **Downgrades.** A namespace that has been purged cannot be opened by
   0.1.0. Accepted.
3. **Scope and access.** Purge only by explicit IDs or keys, as an admin
   operation. No purge by search or filter.
4. **No interim.** No `forget_history` variant of `namespace_compact` before
   purge ships.

## Design

### The operation

`log_purge`, defined once in `api/ops.go`, in the `admin` MCP tool set
only (like `log_read`). It is always available over HTTP to key holders.

Input:

- `namespace`
- `targets`: one or more of `{memory_id}`, `{collection, key}`, `{event_id}`
  or `{entity_id}`
- `reason`: a short label stored in the audit record, for example
  `"gdpr-erasure-1234"`

What it does:

1. If a memory or state document target is still live, delete it first with
   an ordinary delete record. Events and entities have no delete operation:
   they stay in place as stubs.
2. Purge every earlier record that carries a value of the target.

A target that no record, snapshot or live item mentions is `not_found`, and
nothing is written (builder's call: a mistyped ID must not look like a
successful erasure).

**Merged entities are purged whole.** An entity target must come with every
entity it was merged with: the survivor it was merged into, and every other
entity merged into that survivor. Otherwise the purge is refused with
`failed_precondition`, nothing is written, and the error lists the missing
IDs (in `details.required`). This holds whichever part of the family is
named, the merged-away entity or the survivor.

Why refuse rather than the alternatives (decided after the first release of
the operation, on a security review that found a purged merged entity's name
still in the survivor):

- *Report and go ahead* (say in the result which entities still hold the
  values). The purge would succeed while the value the caller set out to
  erase survives, and an erasure that half happens is the failure purge
  exists to prevent.
- *Scrub only the inherited values from the survivor.* `entity_merge` puts
  the merged entity's name and aliases into the survivor's aliases and its
  attributes under the survivor's (the survivor's win on a clash); after
  that, nothing records which alias or attribute came from where, and a
  later `entity_update` may add the same value again on its own. Scrubbing
  could remove the survivor's own data or miss a copy, and neither can be
  ruled out.
- *Refuse unless the family is complete* is the only one of the three that
  is correct and provable: when the purge runs, every entity that ever held
  a merged value is a target, so every record that held one is stubbed.

The family is read from the state at the head: merges cannot be undone,
and `redirects` always maps a merged-away ID to the last survivor, so the
family of a survivor is the survivor plus every ID that redirects to it.
That holds even when compaction has dropped the merge records. The check
runs only when a purge is requested, never on replay, so it can change
without making old logs unreadable. A caller who wants to keep the
survivor's own values purges the family and writes them again with
`entity_resolve` or `entity_update`; the purged entities stay as stubs.

Answer: the `seq` of the purge record, and the number of log records
redacted, log segments and snapshots rewritten, and `.torn` files deleted.

### Log records (rule 7: new cases only)

- `history.purge` (purgeImage): `{targets, reason}`. A new op. It is written
  through `batch.add` like every other record (rule 1), so the decision to
  purge is durable before any byte is rewritten. Applying it redacts the
  targets wherever the state holds them (see below) and counts the purge in
  the namespace's `purges`, which `namespace_stats` returns.
- **Stubs.** A record that carried a target's value is replaced by a record
  with the same `seq`, `ts`, `op` and `actor`, whose image is the target's
  stub: the image with `purged: true` and only the fields that identity,
  ordering and versions depend on. (Builder's call: the proposal had a
  separate `redacted` op. Keeping the original op with a new `purged` field
  needs no new case in `apply` and gives the same compatibility: a purged
  namespace always holds a `history.purge` record, which 0.1.0 refuses.)

  | Target          | Records stubbed                                   | A stub keeps                                         |
  |-----------------|---------------------------------------------------|------------------------------------------------------|
  | memory          | `memory.put` of the ID                            | `id`, `created_at`, `updated_at`, `seq`              |
  | state document  | `state.put`, `state.delete` of the collection/key | `collection`, `key`, `version`, `deleted`, times, `seq`; `value` is `null` |
  | event           | `event.append` of the ID                          | `id`, `type`, `ts`, `seq`                            |
  | entity          | `entity.put` of the ID, `entity.merge` into it    | `id`, `type`, `merged_from`, times, `seq`; `name` is empty |

  Applying a stub is applying an ordinary record of that op, so later
  records (update, delete, merge) apply exactly as before, and replay stays
  deterministic (rule 2). A stubbed entity's names are not indexed: nothing
  resolves to it by name.

  The engine never writes a stub as a fresh record. Only the purge rewrite
  produces one.

What stays, and is documented: the identifiers themselves (memory, event and
entity IDs, collections and keys) are in the purge record and the stubs. Do
not put personal data in keys. Entities that were merged are purged
together (see above), so no merged name, alias or attribute stays behind.

### Applying the purge record

Applying `history.purge` replaces every image of a target that the state
holds with its stub: a memory (and its vector, keyword index entry and
entity links), every version of a state document in its history, an event in
the timeline, an entity and its names. Stubbing a stub changes nothing, so
the result is the same whether the records before it were already redacted
or not. That is what makes the state after a purge the same as the state
replayed from the redacted log, and what lets an interrupted purge be
finished on the next open.

### Rewriting a segment (the rule 8 exception)

A new function in `internal/wal`:

```go
Redact(replacements map[uint64][]byte) (segments int, err error)
```

It replaces the payloads of the given records, in closed segments only:

1. The caller rotates first, so that every record to replace is in a closed
   segment. `Redact` refuses an index in the active segment.
2. For each affected segment, copy it frame by frame into
   `<name>.redact.tmp`, substituting the replacement payloads. Every frame
   keeps its kind bits (`kindDurable`, `kindCont`, …): what they say about
   when it was written stays true. Every CRC is computed afresh.
3. Fsync the copy, read it back with the same code that validates segments
   at open (it must hold the same number of records, all intact), rename it
   over the segment, and fsync the directory.
4. Swap the segment's in-memory description for the new one. Readers of the
   log hold a read lock that the swap waits for, so no read ever mixes the
   old file's offsets with the new file's bytes.

`.redact.tmp` files are not segments: `segmentFiles` ignores them, and open
deletes any leftovers.

Each segment is either the old file or the complete new one, at every
instant. A crash between two segments leaves some rewritten and some not;
the next open finishes the job (see below). Either way the namespace opens
to the same state, because applying the purge record normalizes it.

Rule 8 in AGENTS.md gains the exception:

> The one exception is `wal.Redact`, used by `log_purge`: it replaces
> whole records in closed segments by copy and rename, never changes how
> many records there are or their indexes, and runs only for a
> `history.purge` record that is already durable in the log.

`internal/wal` still decides alone what an interrupted write is.

### Finishing an interrupted purge

Builder's call: instead of scanning the whole log at every open for
unfinished purges, the purge writes a marker file, `purge-pending.json`,
before its record is committed. The marker holds the record's `seq` and the
SHA-256 of its bytes. On open, after replay:

- **No marker.** Nothing to do.
- **Marker, and the record at that `seq` is the one it names.** The purge was
  committed: redo every step after the commit (rotate, redact, rewrite
  snapshots, delete `.torn` files). Each step is idempotent. Then delete the
  marker.
- **Marker, but no such record.** The purge never committed: delete the
  marker.

### Everything else that holds the value

- **Snapshots.** Every snapshot is rewritten with the purge applied to the
  state it holds, under the same name (write, flush, rename). Builder's call:
  the proposal deleted them, but once compaction has run the base snapshot
  is the only copy of the history before it and cannot be deleted. A
  snapshot that cannot be read is deleted: it was unusable already, and it
  may hold the value.
- **The time-travel cache.** Every cached view of the namespace is evicted,
  and a view that was being built while the purge ran is not cached.
- **`.torn` files** (bytes cut off by crash recovery). They may hold an
  unacknowledged copy of a value. The purge deletes them and reports the
  count.
- **The active segment and the OS page cache.** Covered by the rotation and
  the fsyncs above. Freed disk blocks are not overwritten (a non-goal, and
  documented).

The purge holds the namespace's snapshot lock (no time-travel read,
snapshot or compaction runs meanwhile) and its write lock (writes wait) from
before the purge record is written until the rewrite is done.

### Compatibility

Holdfast 0.1.0 cannot open a log that contains `history.purge`; it stops
with "unknown operation … written by a newer version". The promise runs the
other way: later versions read 0.1.0 logs, and that still holds; the v0.1.0
fixture in `internal/wal/testdata` keeps opening unchanged.

`namespace_stats` reports `purges` so operators know a namespace can no
longer be opened by 0.1.0. The CHANGELOG and docs/running.md say that
downgrading below the version that adds purge is not possible after a purge.

### Testing

- Replay equivalence (`TestReplayReproducesLiveState`'s property) with
  purges of every kind of target, including a purge followed by more writes
  to the same key.
- A crash at every step of a purge (marker written, record committed, each
  segment copied, renamed and synced, each snapshot rewritten, marker
  removed), using the fault-injection pattern of
  `TestCrashWhileSnapshottingOrCompacting`. Every segment left behind is
  byte for byte either its old or its new version, the namespace reopens to
  the same state, and the redaction is complete.
- A search through every file in the namespace directory for the purged
  content's bytes after a purge. None may be found.
- The v0.1.0 log fixture in `internal/wal/testdata` still opens, and a copy
  of it can be redacted.
- `wal.Redact` refuses what it must: an index in the active segment, before
  the log's start or past its end, an empty or oversized payload.
