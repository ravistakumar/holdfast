// Package engine is Holdfast's storage engine: a durable memory and state
// store for long-running AI agents, usable as a Go library with no network
// in sight.
//
// # Model
//
// Data lives in namespaces. A namespace is an isolated space, typically one
// agent, user, project or tenant, and holds four kinds of record:
//
//   - Memories: text with an embedding, searchable by meaning and by keyword.
//   - State: versioned JSON documents addressed by collection and key, with
//     compare-and-swap writes.
//   - Events: an append-only timeline of what happened, including tool calls.
//   - Entities: canonical people, projects, files and so on, with alias-based
//     resolution so that "Acme" and "ACME Inc." are one thing.
//
// # The log is the truth
//
// Each namespace owns one append-only write-ahead log. Every change is a
// record in that log, and all in-memory structures (maps, the vector index,
// the keyword index) are derived from it by a deterministic state machine.
// Three rules keep that true:
//
//  1. Resolve, then log, then apply. Anything non-deterministic (the clock,
//     new IDs, embedding vectors) is decided before a record is written, so
//     replaying the log never calls the clock or an embedding model.
//  2. Every record is a complete image of what it changes, never a diff
//     against earlier state, so each record can be understood on its own.
//  3. The live write path and crash recovery run the same apply function on
//     the same bytes, so what you read after a restart is what you read
//     before it.
//
// Time travel, audit history, backups and replication all fall out of this:
// each is some way of reading or copying a log prefix.
//
// # Concurrency
//
// A namespace has a single writer at a time and any number of concurrent
// readers. Namespaces are independent of one another, which is also what
// makes them the unit of placement when the engine is clustered.
package engine
