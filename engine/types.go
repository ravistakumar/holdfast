package engine

import (
	"encoding/json"
	"time"
)

// The record types below are the engine's public data model. Their JSON form
// is also the HTTP and MCP wire format and the image stored in the log, and
// the `desc` tags feed the published JSON Schemas, so a change here is an API
// change.

// Memory is a piece of text an agent wants to recall later.
type Memory struct {
	ID        string         `json:"id" desc:"Unique ID, prefixed mem_."`
	Content   string         `json:"content" desc:"The remembered text."`
	Kind      string         `json:"kind,omitempty" desc:"Free-form label such as fact, preference, decision, episode or summary."`
	Metadata  map[string]any `json:"metadata,omitempty" desc:"Arbitrary JSON object stored with the memory. Search filters apply to it."`
	Entities  []string       `json:"entities,omitempty" desc:"IDs of the entities this memory is about."`
	Source    string         `json:"source,omitempty" desc:"Provenance, for example an event ID or a URL."`
	CreatedAt time.Time      `json:"created_at"`
	UpdatedAt time.Time      `json:"updated_at"`
	Seq       uint64         `json:"seq" desc:"Log sequence number of the last write to this record."`
	Embedding []float32      `json:"embedding,omitempty" desc:"Unit-length embedding vector. Present only when include_embedding is true."`
	Purged    bool           `json:"purged,omitempty" desc:"True for a stub left by log_purge: the values of this memory were removed from the history, and only its id, times and seq remain."`
}

// MemoryHit is a memory returned by a search, with its scores.
type MemoryHit struct {
	Memory
	Score       float64  `json:"score" desc:"Relevance used for ranking. Comparable within one response only."`
	VectorScore *float64 `json:"vector_score,omitempty" desc:"Cosine similarity between query and memory, from -1 to 1. Use this for absolute thresholds."`
	TextScore   *float64 `json:"text_score,omitempty" desc:"BM25 keyword score. Higher is better; unbounded."`
}

// StateDoc is one version of a JSON document in a collection.
type StateDoc struct {
	Collection string          `json:"collection" desc:"Collection the document belongs to."`
	Key        string          `json:"key" desc:"Key of the document within its collection."`
	Value      json.RawMessage `json:"value" desc:"The stored JSON value. Any JSON type."`
	Version    uint64          `json:"version" desc:"Per-key version: 1 on first write, +1 on every write or delete. Pass as if_version for compare-and-swap."`
	Deleted    bool            `json:"deleted,omitempty" desc:"True for the tombstone left by a delete. Appears in history only."`
	CreatedAt  time.Time       `json:"created_at"`
	UpdatedAt  time.Time       `json:"updated_at"`
	Seq        uint64          `json:"seq" desc:"Log sequence number of this version."`
	Purged     bool            `json:"purged,omitempty" desc:"True for a stub left by log_purge: the values of this document were removed from the history, and only its key, version, times and seq remain."`
}

// Event is one entry in a namespace's timeline: a message, a tool call, an
// action, an observation, an error.
type Event struct {
	ID         string          `json:"id" desc:"Unique ID, prefixed evt_."`
	Type       string          `json:"type" desc:"What kind of event this is, for example message, tool_call, action, observation, error."`
	Actor      string          `json:"actor,omitempty" desc:"Who or what produced the event, for example user, assistant or agent:planner."`
	Session    string          `json:"session,omitempty" desc:"Groups the events of one run, conversation or task."`
	ParentID   string          `json:"parent_id,omitempty" desc:"ID of the event that caused this one."`
	Tool       string          `json:"tool,omitempty" desc:"Tool name, for tool-call events."`
	Status     string          `json:"status,omitempty" desc:"Outcome, for example ok or error."`
	DurationMS *int64          `json:"duration_ms,omitempty" desc:"How long the action took, in milliseconds."`
	Payload    json.RawMessage `json:"payload,omitempty" desc:"Arbitrary JSON detail, for example a tool call's input and output."`
	Entities   []string        `json:"entities,omitempty" desc:"IDs of the entities this event involves."`
	TS         time.Time       `json:"ts" desc:"When the event happened."`
	Seq        uint64          `json:"seq" desc:"Log sequence number, which orders events by when they were recorded."`
	Purged     bool            `json:"purged,omitempty" desc:"True for a stub left by log_purge: the values of this event were removed from the history, and only its id, type, ts and seq remain."`
}

// Entity is a canonical thing that memories and events refer to: a person, an
// organization, a project, a repository, a file, a concept.
type Entity struct {
	ID         string         `json:"id" desc:"Unique ID, prefixed ent_."`
	Type       string         `json:"type" desc:"Entity type, for example person, org, project, repo or file."`
	Name       string         `json:"name" desc:"Canonical display name."`
	Aliases    []string       `json:"aliases,omitempty" desc:"Other names that resolve to this entity."`
	Attributes map[string]any `json:"attributes,omitempty" desc:"Arbitrary JSON object describing the entity."`
	MergedFrom []string       `json:"merged_from,omitempty" desc:"IDs of entities that were merged into this one. They still resolve here."`
	CreatedAt  time.Time      `json:"created_at"`
	UpdatedAt  time.Time      `json:"updated_at"`
	Seq        uint64         `json:"seq" desc:"Log sequence number of the last write to this record."`
	Purged     bool           `json:"purged,omitempty" desc:"True for a stub left by log_purge: the values of this entity were removed from the history, and only its id, type, merged_from, times and seq remain."`
}

// EntityRef points at an entity either by ID or by type and name.
type EntityRef struct {
	ID   string `json:"id,omitempty" desc:"ID of an existing entity. Use this or type and name."`
	Type string `json:"type,omitempty" desc:"Entity type, used together with name."`
	Name string `json:"name,omitempty" desc:"Entity name, matched against names and aliases of the given type."`
}

// EntityCandidate is an entity that resembles a name, with how closely.
type EntityCandidate struct {
	Entity Entity  `json:"entity"`
	Score  float64 `json:"score" desc:"Name similarity from 0 to 1 (trigram overlap)."`
}

// Record is one entry of a namespace's write-ahead log, and the unit of the
// change feed.
type Record struct {
	Seq   uint64          `json:"seq" desc:"Position in the namespace log, starting at 1 with no gaps."`
	TS    time.Time       `json:"ts" desc:"Commit time. Never decreases along the log."`
	Op    string          `json:"op" desc:"What changed: namespace.meta, memory.put, memory.delete, state.put, state.delete, event.append, entity.put, entity.merge or history.purge."`
	Actor string          `json:"actor,omitempty" desc:"Identity of the caller that made the change, for example key:ci for the API key named ci. Absent when callers are anonymous (no API keys set)."`
	Data  json.RawMessage `json:"data" desc:"The complete new image of what changed."`
}

// NamespaceStats summarizes a namespace.
type NamespaceStats struct {
	Name        string         `json:"name"`
	Exists      bool           `json:"exists" desc:"False if nothing has ever been written to this namespace."`
	Seq         uint64         `json:"seq" desc:"Sequence number of the latest write."`
	UpdatedAt   *time.Time     `json:"updated_at,omitempty" desc:"Time of the latest write."`
	Memories    int            `json:"memories"`
	StateDocs   int            `json:"state_docs"`
	Collections map[string]int `json:"collections,omitempty" desc:"Live document count per state collection."`
	Events      int            `json:"events"`
	Entities    int            `json:"entities"`
	Embedder    string         `json:"embedder,omitempty" desc:"Embedder that produced this namespace's vectors."`
	Dimensions  int            `json:"dimensions,omitempty" desc:"Size of this namespace's embedding vectors."`
	LogBytes    int64          `json:"log_bytes,omitempty" desc:"Size of the write-ahead log on disk."`
	SnapshotSeq uint64         `json:"snapshot_seq,omitempty" desc:"Sequence number of the newest snapshot on disk. Opening the namespace replays only the records after it."`
	OldestSeq   uint64         `json:"oldest_seq,omitempty" desc:"The earliest as_of_seq that can still be read. Absent when the whole history is kept; set once compaction has removed older history."`
	OldestTime  *time.Time     `json:"oldest_time,omitempty" desc:"Commit time of oldest_seq: the earliest as_of that can still be read, apart from times before the namespace's first write, which read as empty."`
	Purges      uint64         `json:"purges,omitempty" desc:"How many log_purge calls have removed values from this namespace's history. Holdfast 0.1.0 cannot open a namespace that has been purged."`
}

// AsOf selects a past point in a namespace's history. The zero value means
// now. Set at most one field.
type AsOf struct {
	// Time selects the state after the last write committed at or before it.
	Time *time.Time
	// Seq selects the state after the write with this sequence number.
	Seq *uint64
}

// IsZero reports whether a selects the present.
func (a AsOf) IsZero() bool { return a.Time == nil && a.Seq == nil }
