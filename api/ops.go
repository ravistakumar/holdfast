package api

import (
	"context"

	"github.com/ravistakumar/holdfast/engine"
)

// This file is the complete list of operations. Each entry pairs
// documentation, written for an AI agent choosing a tool, with a handler that
// does nothing but translate arguments into an engine call. Adding an
// operation means adding an entry here; every transport, the generated
// reference and the OpenAPI document pick it up.

// --- argument and result types ---------------------------------------------

type memoryAddParams struct {
	engine.MemoryInput
	nsParam
}

type memorySearchParams struct {
	engine.MemoryQuery
	nsParam
	asOfParam
}

type memoryGetParams struct {
	ID               string `json:"id" desc:"ID of the memory."`
	IncludeEmbedding bool   `json:"include_embedding,omitempty" desc:"Include the memory's embedding vector in the response."`
	nsParam
	asOfParam
}

type memoryUpdateParams struct {
	engine.MemoryPatch
	nsParam
}

type memoryDeleteParams struct {
	ID string `json:"id" desc:"ID of the memory to delete."`
	nsParam
}

type memoryResult struct {
	Memory engine.Memory `json:"memory"`
}

type deletedResult struct {
	Deleted bool `json:"deleted" desc:"True if something was deleted; false if there was nothing to delete."`
}

type statePutParams struct {
	engine.StatePut
	nsParam
}

type stateGetParams struct {
	Collection string `json:"collection,omitempty" desc:"Collection the document is in." default:"default"`
	Key        string `json:"key" desc:"Key of the document."`
	nsParam
	asOfParam
}

type stateListParams struct {
	engine.StateQuery
	nsParam
	asOfParam
}

type stateDeleteParams struct {
	Collection string  `json:"collection,omitempty" desc:"Collection the document is in." default:"default"`
	Key        string  `json:"key" desc:"Key of the document to delete."`
	IfVersion  *uint64 `json:"if_version,omitempty" desc:"Compare-and-swap: delete only if the document is currently at this version."`
	nsParam
}

type stateHistoryParams struct {
	Collection string `json:"collection,omitempty" desc:"Collection the document is in." default:"default"`
	Key        string `json:"key" desc:"Key of the document."`
	Limit      int    `json:"limit,omitempty" desc:"Maximum number of versions to return." default:"20" min:"1" max:"1000"`
	nsParam
	asOfParam
}

type documentResult struct {
	Document engine.StateDoc `json:"document"`
}

type versionsResult struct {
	Versions []engine.StateDoc `json:"versions" desc:"Versions of the document, newest first. A version with deleted set marks a delete."`
}

type eventAppendParams struct {
	engine.EventInput
	nsParam
}

type eventListParams struct {
	engine.EventQuery
	nsParam
	asOfParam
}

type eventGetParams struct {
	ID string `json:"id" desc:"ID of the event."`
	nsParam
	asOfParam
}

type eventResult struct {
	Event engine.Event `json:"event"`
}

type entityResolveParams struct {
	engine.EntityResolve
	nsParam
}

type entityGetParams struct {
	engine.EntityRef
	nsParam
	asOfParam
}

type entityListParams struct {
	engine.EntityQuery
	nsParam
	asOfParam
}

type entityUpdateParams struct {
	engine.EntityPatch
	nsParam
}

type entityMergeParams struct {
	From string `json:"from" desc:"ID of the duplicate entity, which is folded in and stops existing on its own."`
	Into string `json:"into" desc:"ID of the entity to keep."`
	nsParam
}

type entityResult struct {
	Entity engine.Entity `json:"entity"`
}

type contextGetParams struct {
	engine.ContextQuery
	nsParam
	asOfParam
}

type noParams struct{}

type namespacesResult struct {
	Namespaces []engine.NamespaceInfo `json:"namespaces" desc:"Every namespace that has been written to, by name."`
	Default    string                 `json:"default" desc:"The namespace used when a request names none."`
}

type namespaceStatsParams struct {
	nsParam
	asOfParam
}

type namespaceOnlyParams struct {
	nsParam
}

type namespaceDeleteParams struct {
	Namespace string `json:"namespace" desc:"Namespace to delete. There is no default: it must be named."`
	Confirm   string `json:"confirm" desc:"Must repeat the namespace name exactly. A guard against deleting the wrong one."`
}

func (p *namespaceDeleteParams) namespaceRef() *string { return &p.Namespace }

type logReadParams struct {
	AfterSeq uint64 `json:"after_seq,omitempty" desc:"Return records with sequence numbers greater than this. Start at 0; then pass next_after_seq from each response." default:"0"`
	Limit    int    `json:"limit,omitempty" desc:"Maximum number of records to return." default:"100" min:"1" max:"1000"`
	nsParam
}

type historyPurgeParams struct {
	engine.PurgeInput
	nsParam
}

// --- the registry ----------------------------------------------------------

func (s *Service) ns(name string) *engine.Namespace { return s.eng.Namespace(name) }

func (s *Service) reader(name string, at asOfParam) (*engine.Reader, error) {
	return s.eng.Namespace(name).Read(at.point())
}

func operations() []*Operation {
	return []*Operation{
		// ---- context ----
		define(Operation{
			Name: "context_get", Title: "Get working context", Group: "context", ReadOnly: true, Idempotent: true, Core: true,
			Summary: "Load everything relevant to a task in one call: matching memories, recent events and current state.",
			Description: "Call this at the start of a task or conversation, with query set to what you are about to do, before answering from scratch. " +
				"It returns the most relevant memories, the latest events (oldest first, optionally limited to one session or entity), " +
				"the requested state documents, and the entities those refer to, all read at one consistent point.",
		}, func(ctx context.Context, s *Service, p *contextGetParams) (*engine.Context, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			return r.Context(ctx, p.ContextQuery)
		}),

		// ---- memory ----
		define(Operation{
			Name: "memory_add", Title: "Remember something", Group: "memory", Core: true,
			Summary: "Store a piece of text for later recall.",
			Description: "Use it for facts, preferences, decisions and lessons that should outlive the current conversation. " +
				"Write one self-contained statement per memory (\"Ada prefers TypeScript for new services\"), not a transcript. " +
				"Link the entities it is about so it can be found through them. To correct a memory, use memory_update instead of adding a contradicting one.",
		}, func(ctx context.Context, s *Service, p *memoryAddParams) (*memoryResult, error) {
			m, err := s.ns(p.Namespace).AddMemory(ctx, p.MemoryInput)
			if err != nil {
				return nil, err
			}
			return &memoryResult{*m}, nil
		}),
		define(Operation{
			Name: "memory_search", Title: "Search memories", Group: "memory", ReadOnly: true, Idempotent: true, Core: true,
			Summary: "Find memories by meaning and keywords, or list the most recent ones.",
			Description: "Give query in natural language. Results are ranked by a fusion of embedding similarity and keyword match; " +
				"narrow them with kind, entity, a metadata filter or a time range. Without a query the newest memories are returned. " +
				"Each hit carries score (ranking, comparable within one response) and, when available, vector_score (cosine similarity).",
		}, func(ctx context.Context, s *Service, p *memorySearchParams) (*engine.MemorySearchResult, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			return r.SearchMemories(ctx, p.MemoryQuery)
		}),
		define(Operation{
			Name: "memory_get", Title: "Get a memory", Group: "memory", ReadOnly: true, Idempotent: true,
			Summary: "Fetch one memory by ID.",
		}, func(ctx context.Context, s *Service, p *memoryGetParams) (*memoryResult, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			m, err := r.GetMemory(p.ID, p.IncludeEmbedding)
			if err != nil {
				return nil, err
			}
			return &memoryResult{*m}, nil
		}),
		define(Operation{
			Name: "memory_update", Title: "Update a memory", Group: "memory", Idempotent: true, Core: true,
			Summary: "Change a memory's text, kind, metadata, links or source, keeping its ID.",
			Description: "Only the fields you pass change. Use this when a remembered fact turns out to be wrong or out of date. " +
				"The previous version stays reachable through time travel (as_of).",
		}, func(ctx context.Context, s *Service, p *memoryUpdateParams) (*memoryResult, error) {
			m, err := s.ns(p.Namespace).UpdateMemory(ctx, p.MemoryPatch)
			if err != nil {
				return nil, err
			}
			return &memoryResult{*m}, nil
		}),
		define(Operation{
			Name: "memory_delete", Title: "Forget a memory", Group: "memory", Destructive: true, Idempotent: true, Core: true,
			Summary:     "Delete a memory by ID.",
			Description: "Deleting an ID that does not exist is not an error; the response says whether anything was deleted.",
		}, func(ctx context.Context, s *Service, p *memoryDeleteParams) (*deletedResult, error) {
			ok, err := s.ns(p.Namespace).DeleteMemory(ctx, p.ID)
			return &deletedResult{ok}, err
		}),

		// ---- state ----
		define(Operation{
			Name: "state_put", Title: "Write state", Group: "state", Idempotent: true, Core: true,
			Summary: "Create or replace a JSON document under a key.",
			Description: "State is for things that have a current value and are read back by key: task lists, plans, progress, settings, checkpoints. " +
				"Every write returns a new version. To update safely when others may be writing, pass the version you read as if_version; " +
				"on version_conflict, read again and retry. Use merge to change some keys of an object without resending all of it.",
		}, func(ctx context.Context, s *Service, p *statePutParams) (*documentResult, error) {
			d, err := s.ns(p.Namespace).PutState(ctx, p.StatePut)
			if err != nil {
				return nil, err
			}
			return &documentResult{*d}, nil
		}),
		define(Operation{
			Name: "state_get", Title: "Read state", Group: "state", ReadOnly: true, Idempotent: true, Core: true,
			Summary:     "Read the JSON document stored under a key.",
			Description: "Fails with not_found if the key does not exist. The returned version is what to pass as if_version on a following state_put.",
		}, func(ctx context.Context, s *Service, p *stateGetParams) (*documentResult, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			d, err := r.GetState(p.Collection, p.Key)
			if err != nil {
				return nil, err
			}
			return &documentResult{*d}, nil
		}),
		define(Operation{
			Name: "state_list", Title: "List state", Group: "state", ReadOnly: true, Idempotent: true, Core: true,
			Summary:     "List the documents of a collection in key order.",
			Description: "Narrow the listing with a key prefix or a filter on the documents' fields. Results are paged with next_cursor.",
		}, func(ctx context.Context, s *Service, p *stateListParams) (*engine.StatePage, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			return r.ListState(p.StateQuery)
		}),
		define(Operation{
			Name: "state_delete", Title: "Delete state", Group: "state", Destructive: true, Idempotent: true, Core: true,
			Summary:     "Delete the document stored under a key.",
			Description: "Deleting a key that does not exist is not an error; the response says whether anything was deleted. The document's earlier versions are erased with it: state_history then starts at the delete. They remain readable with as_of until compaction removes that part of the history.",
		}, func(ctx context.Context, s *Service, p *stateDeleteParams) (*deletedResult, error) {
			ok, err := s.ns(p.Namespace).DeleteState(ctx, p.Collection, p.Key, p.IfVersion)
			return &deletedResult{ok}, err
		}),
		define(Operation{
			Name: "state_history", Title: "State history", Group: "state", ReadOnly: true, Idempotent: true,
			Summary:     "List the recent versions of a document, newest first.",
			Description: "Shows how a document changed, including deletes. Only the most recent versions are listed, and none from before the last delete; use as_of on state_get to read further back.",
		}, func(ctx context.Context, s *Service, p *stateHistoryParams) (*versionsResult, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			v, err := r.StateHistory(p.Collection, p.Key, p.Limit)
			if err != nil {
				return nil, err
			}
			return &versionsResult{v}, nil
		}),

		// ---- events ----
		define(Operation{
			Name: "event_append", Title: "Record an event", Group: "event", Core: true,
			Summary: "Append an event to the timeline: a message, a tool call, an action, an observation, an error.",
			Description: "The timeline is the record of what happened and in what order. Events are never changed after they are written. " +
				"Set session to group the events of one run, tool/status/duration_ms/payload to log a tool call, and parent_id to link an effect to its cause. " +
				"Use event_append for what happened and memory_add for what should be remembered about it.",
		}, func(ctx context.Context, s *Service, p *eventAppendParams) (*eventResult, error) {
			ev, err := s.ns(p.Namespace).AppendEvent(ctx, p.EventInput)
			if err != nil {
				return nil, err
			}
			return &eventResult{*ev}, nil
		}),
		define(Operation{
			Name: "event_list", Title: "List events", Group: "event", ReadOnly: true, Idempotent: true, Core: true,
			Summary:     "Read the timeline, newest first by default.",
			Description: "Filter by session, type, actor, tool, status, entity, cause or time range. Results are paged with next_cursor.",
		}, func(ctx context.Context, s *Service, p *eventListParams) (*engine.EventPage, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			return r.ListEvents(p.EventQuery)
		}),
		define(Operation{
			Name: "event_get", Title: "Get an event", Group: "event", ReadOnly: true, Idempotent: true,
			Summary: "Fetch one event by ID.",
		}, func(ctx context.Context, s *Service, p *eventGetParams) (*eventResult, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			ev, err := r.GetEvent(p.ID)
			if err != nil {
				return nil, err
			}
			return &eventResult{*ev}, nil
		}),

		// ---- entities ----
		define(Operation{
			Name: "entity_resolve", Title: "Resolve an entity", Group: "entity", Idempotent: true, Core: true,
			Summary: "Get the canonical entity for a name, creating it if it does not exist.",
			Description: "Use it to turn a mention (\"ACME Inc.\", \"the billing service\") into a stable entity ID. " +
				"A name matches an existing entity of the same type when it equals its name or an alias, ignoring case and punctuation. " +
				"Similar-looking entities are returned as candidates rather than matched silently; if a candidate is the same thing, call entity_merge. " +
				"You rarely need this before memory_add or event_append: both accept entities as {type, name} and resolve them the same way.",
		}, func(ctx context.Context, s *Service, p *entityResolveParams) (*engine.EntityResolution, error) {
			return s.ns(p.Namespace).ResolveEntity(ctx, p.EntityResolve)
		}),
		define(Operation{
			Name: "entity_get", Title: "Get an entity", Group: "entity", ReadOnly: true, Idempotent: true,
			Summary:     "Fetch an entity by ID, or by type and name.",
			Description: "Pass id, or both type and name. An ID that was merged into another entity returns the surviving entity.",
		}, func(ctx context.Context, s *Service, p *entityGetParams) (*entityResult, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			ent, err := r.GetEntity(p.EntityRef)
			if err != nil {
				return nil, err
			}
			return &entityResult{*ent}, nil
		}),
		define(Operation{
			Name: "entity_list", Title: "List entities", Group: "entity", ReadOnly: true, Idempotent: true,
			Summary:     "List entities, ordered by type and name.",
			Description: "Filter by type, or by text contained in a name or alias. Results are paged with next_cursor.",
		}, func(ctx context.Context, s *Service, p *entityListParams) (*engine.EntityPage, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			return r.ListEntities(p.EntityQuery)
		}),
		define(Operation{
			Name: "entity_update", Title: "Update an entity", Group: "entity", Idempotent: true,
			Summary:     "Rename an entity, change its aliases, or change its attributes.",
			Description: "Only the fields you pass change. Use add_aliases when you learn another name for something you already know.",
		}, func(ctx context.Context, s *Service, p *entityUpdateParams) (*entityResult, error) {
			ent, err := s.ns(p.Namespace).UpdateEntity(ctx, p.EntityPatch)
			if err != nil {
				return nil, err
			}
			return &entityResult{*ent}, nil
		}),
		define(Operation{
			Name: "entity_merge", Title: "Merge entities", Group: "entity", Destructive: true,
			Summary: "Fold one entity into another when both are the same real-world thing.",
			Description: "The entity given as into survives and takes on the other's names and attributes. " +
				"Every memory and event linked to the merged entity now links to the survivor, and the merged ID keeps resolving to it. This cannot be undone.",
		}, func(ctx context.Context, s *Service, p *entityMergeParams) (*engine.EntityMergeResult, error) {
			return s.ns(p.Namespace).MergeEntities(ctx, p.From, p.Into)
		}),

		// ---- namespaces ----
		define(Operation{
			Name: "namespace_list", Title: "List namespaces", Group: "namespace", ReadOnly: true, Idempotent: true,
			Summary: "List the namespaces that exist.",
		}, func(ctx context.Context, s *Service, _ *noParams) (*namespacesResult, error) {
			list, err := s.eng.Namespaces()
			if err != nil {
				return nil, err
			}
			return &namespacesResult{Namespaces: list, Default: s.opts.DefaultNamespace}, nil
		}),
		define(Operation{
			Name: "namespace_stats", Title: "Namespace statistics", Group: "namespace", ReadOnly: true, Idempotent: true,
			Summary: "Count what a namespace holds and report its latest sequence number.",
		}, func(ctx context.Context, s *Service, p *namespaceStatsParams) (*engine.NamespaceStats, error) {
			r, err := s.reader(p.Namespace, p.asOfParam)
			if err != nil {
				return nil, err
			}
			st, err := r.Stats()
			if err != nil {
				return nil, err
			}
			return &st, nil
		}),
		define(Operation{
			Name: "namespace_reembed", Title: "Re-embed a namespace", Group: "namespace", Admin: true, Idempotent: true,
			Summary: "Rebuild a namespace's vectors with the server's current embedder.",
			Description: "Run this after changing the embedding model, or after enabling one on a namespace written without. " +
				"The namespace stays usable meanwhile; memories not yet re-embedded are found by keywords only.",
		}, func(ctx context.Context, s *Service, p *namespaceOnlyParams) (*engine.ReembedResult, error) {
			return s.ns(p.Namespace).Reembed(ctx)
		}),
		define(Operation{
			Name: "namespace_compact", Title: "Compact a namespace", Group: "namespace", Admin: true, Idempotent: true,
			Summary: "Snapshot a namespace now and drop the history its retention settings no longer keep.",
			Description: "This happens on its own every few thousand writes. Run it to make deletions physical without waiting: " +
				"once the history that held a deleted value is older than the server's retention (--retain-for, --retain-records), " +
				"compaction deletes the log files and snapshots that contain it. With the default retention, which keeps everything, " +
				"it only writes a snapshot, so that the next start is fast. Reads before oldest_seq fail afterwards.",
		}, func(ctx context.Context, s *Service, p *namespaceOnlyParams) (*engine.CompactResult, error) {
			return s.ns(p.Namespace).Compact()
		}),
		define(Operation{
			Name: "namespace_delete", Title: "Delete a namespace", Group: "namespace", Admin: true, Destructive: true, Idempotent: true,
			Summary:     "Permanently delete a namespace with everything in it, including its history.",
			Description: "Everything in the namespace is removed from disk at once, including its history. It cannot be undone.",
		}, func(ctx context.Context, s *Service, p *namespaceDeleteParams) (*deletedResult, error) {
			if p.Confirm != p.Namespace {
				return nil, engine.Errorf(engine.CodeInvalidArgument, "confirm must repeat the namespace name %q exactly", p.Namespace)
			}
			ok, err := s.eng.DeleteNamespace(ctx, p.Namespace)
			return &deletedResult{ok}, err
		}),

		// ---- log ----
		define(Operation{
			Name: "log_read", Title: "Read the change log", Group: "log", ReadOnly: true, Idempotent: true, Admin: true,
			Summary: "Read a namespace's append-only log: every change ever made, in order.",
			Description: "This is the audit trail and the change feed. Remember next_after_seq and pass it as after_seq to follow changes exactly once. " +
				"Records carry complete images, including values that were later deleted, which is why this is an operator-level operation. " +
				"When the server compacts history (--retain-for, --retain-records), the log starts at the oldest record kept, and after_seq before it is an error naming oldest_seq.",
		}, func(ctx context.Context, s *Service, p *logReadParams) (*engine.LogPage, error) {
			return s.ns(p.Namespace).ReadLog(p.AfterSeq, p.Limit)
		}),
		define(Operation{
			Name: "log_purge", Title: "Purge values from the history", Group: "log", Admin: true, Destructive: true, Idempotent: true,
			Summary: "Remove the values of named memories, state documents, events or entities from the whole history, for good.",
			Description: "Deleting stops a value from being returned, but the history keeps it: as_of and log_read still show it. " +
				"Use log_purge when a value must be gone for good, such as a leaked secret or personal data under an erasure request. " +
				"Name each item by ID, or by collection and key; purge never matches by content, so search first. " +
				"A memory or state document that still exists is deleted. Every earlier record of the items is replaced by a stub that keeps only " +
				"IDs, keys, versions and times, and snapshots and files of incomplete writes are rewritten or deleted. " +
				"Events and entities stay as such stubs, marked purged. " +
				"An entity must be purged together with every entity it was merged with (the survivor and everything merged into it); " +
				"otherwise the purge is refused with failed_precondition and details.required lists the IDs to add. The IDs and keys themselves and reason stay in the log as the audit trail. " +
				"Writes to the namespace wait while it runs. It cannot be undone, and Holdfast 0.1.0 can no longer open the namespace afterwards.",
		}, func(ctx context.Context, s *Service, p *historyPurgeParams) (*engine.PurgeResult, error) {
			return s.ns(p.Namespace).Purge(ctx, p.PurgeInput)
		}),
	}
}
