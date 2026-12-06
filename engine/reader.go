package engine

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"

	"github.com/ravistakumar/holdfast/internal/wal"
)

// Reader is a read-only view of one namespace. Created with the zero AsOf it
// reads the present: every call sees the latest writes, and it keeps working
// if the namespace is created, or deleted and created again, after the reader
// was. Created for a point in the namespace's history it reads that point,
// however much is written afterwards. It is safe for concurrent use and cheap
// to create.
//
// Values returned by a Reader share memory with the engine. Treat them as
// read-only.
type Reader struct {
	e    *Engine
	name string

	// fixed readers stand for one point in history. Their state is snap once
	// that has been built. Until then, a reader fixed at what was the latest
	// write reads the live state of ns for as long as that is still at pin:
	// most such readers are used once, immediately, and never need a
	// snapshot.
	fixed bool
	pin   uint64
	snap  atomic.Pointer[state]

	// ns is the namespace last read from; nil if nothing has been written to
	// it. A reader of the present looks it up again once it is gone.
	ns atomic.Pointer[namespace]
}

// emptyState is what a namespace that has never been written looks like. It
// is shared and never modified.
var emptyState = newState(1)

// Read returns a view of the namespace as of the given point; the zero AsOf
// means now. Reading never creates a namespace: a name that has never been
// written simply reads as empty.
func (n *Namespace) Read(asOf AsOf) (*Reader, error) {
	ns, err := n.e.open(n.name, false)
	if err != nil {
		return nil, err
	}
	r := &Reader{e: n.e, name: n.name}
	explicit := asOf.Seq != nil || asOf.Time != nil
	if ns == nil {
		if asOf.Time != nil && asOf.Seq != nil {
			return nil, Errorf(CodeInvalidArgument, "set as_of or as_of_seq, not both")
		}
		if asOf.Seq != nil && *asOf.Seq > 0 {
			return nil, Errorf(CodeInvalidArgument, "as_of_seq %d is ahead of the latest write (0)", *asOf.Seq).With("latest_seq", 0)
		}
		if explicit {
			r.fixed = true
			r.snap.Store(emptyState)
		}
		return r, nil
	}
	r.ns.Store(ns)
	st, head, err := n.e.snapshot(ns, asOf)
	if err != nil {
		return nil, err
	}
	switch {
	case st != nil:
		r.fixed = true
		r.snap.Store(st)
	case explicit:
		// The point asked for is the latest write. Remember which one that
		// is: the namespace will move on, and this reader must not.
		r.fixed, r.pin = true, head
	}
	return r, nil
}

// view runs fn against the state the reader stands for.
func (r *Reader) view(fn func(st *state)) error {
	_, err := r.read(fn)
	return err
}

// read runs fn against the state the reader stands for. If that was the live
// state of a namespace, read returns the namespace; a snapshot needs no lock
// and returns nil.
func (r *Reader) read(fn func(st *state)) (*namespace, error) {
	if st := r.snap.Load(); st != nil {
		fn(st)
		return nil, nil
	}
	ns := r.ns.Load()
	if !r.fixed {
		if ns == nil || ns.gone.Load() {
			// Nothing had been written when this reader last looked, or the
			// namespace has been deleted or closed since. Look the name up
			// again rather than answer from what is no longer there.
			var err error
			if ns, err = r.e.open(r.name, false); err != nil {
				return nil, err
			}
			r.ns.Store(ns)
			if ns == nil {
				fn(emptyState)
				return nil, nil
			}
		}
		ns.mu.RLock()
		defer ns.mu.RUnlock()
		fn(ns.st)
		return ns, nil
	}
	for {
		if r.readAtPin(ns, fn) {
			return ns, nil
		}
		// The namespace has moved past the point this reader is fixed at.
		// From here on the reader needs that point rebuilt from the log.
		st, _, err := r.e.snapshot(ns, AsOf{Seq: &r.pin})
		if err != nil {
			return nil, err
		}
		if st != nil {
			r.snap.Store(st)
			fn(st)
			return nil, nil
		}
	}
}

// readAtPin runs fn against the live state if that is still at the reader's
// pin, and reports whether it did.
func (r *Reader) readAtPin(ns *namespace, fn func(st *state)) bool {
	ns.mu.RLock()
	defer ns.mu.RUnlock()
	if ns.st.seq != r.pin {
		return false
	}
	fn(ns.st)
	return true
}

// Stats summarizes the namespace.
func (r *Reader) Stats() (NamespaceStats, error) {
	var out NamespaceStats
	live, err := r.read(func(st *state) { out = st.stats(r.name) })
	if err != nil {
		return NamespaceStats{}, err
	}
	if live != nil {
		out.LogBytes = live.log.Size()
		live.smu.RLock()
		out.SnapshotSeq = live.snapSeqLocked()
		out.OldestSeq, out.OldestTime = live.horizonLocked()
		live.smu.RUnlock()
	}
	return out, nil
}

// ContextQuery asks for everything an agent needs to resume work, in one
// round trip.
type ContextQuery struct {
	Query       string     `json:"query,omitempty" desc:"What you are about to work on, in natural language. Selects the most relevant memories. Omit to get the most recent ones."`
	Session     string     `json:"session,omitempty" desc:"Only include events of this session."`
	Entity      *EntityRef `json:"entity,omitempty" desc:"Focus on one entity, given as {id} or {type, name}: only memories and events linked to it are included."`
	Collection  string     `json:"collection,omitempty" desc:"State collection to include documents from." default:"default"`
	Keys        []string   `json:"keys,omitempty" desc:"Keys of the state documents to include, at most 200. Omit to include the first documents of the collection."`
	MemoryLimit int        `json:"memory_limit,omitempty" desc:"Maximum number of memories." default:"8" min:"1" max:"50"`
	EventLimit  int        `json:"event_limit,omitempty" desc:"Maximum number of events." default:"10" min:"1" max:"200"`
	StateLimit  int        `json:"state_limit,omitempty" desc:"Maximum number of state documents when keys is omitted." default:"20" min:"1" max:"200"`
}

// Context is a consistent bundle of what a namespace knows: all four parts
// are read at the same point in the log.
type Context struct {
	Memories []MemoryHit `json:"memories" desc:"Relevant memories, best first."`
	Events   []Event     `json:"events" desc:"The most recent matching events, in chronological order (oldest first)."`
	State    []StateDoc  `json:"state" desc:"The requested state documents. Keys that do not exist are left out."`
	Entities []Entity    `json:"entities" desc:"The entities that the returned memories and events link to, so their IDs can be read as names."`
	Mode     string      `json:"mode" desc:"How the memories were ranked: hybrid, vector, text or recent."`
	Notice   string      `json:"notice,omitempty" desc:"Present when memory search could not run as requested. Explains why and what to do."`
	Seq      uint64      `json:"seq" desc:"Log sequence number this context reflects. Pass it as as_of_seq to read the same point again."`
}

// MaxContextKeys bounds the keys of one context request, as state_limit
// bounds the documents listed when keys is omitted.
const MaxContextKeys = 200

// maxContextEntities bounds the entity list of a context bundle.
const maxContextEntities = 50

// Context assembles the working context for an agent turn: relevant
// memories, the recent timeline, and current state, read at one consistent
// point.
func (r *Reader) Context(ctx context.Context, q ContextQuery) (*Context, error) {
	coll, err := checkCollection(q.Collection)
	if err != nil {
		return nil, err
	}
	if len(q.Keys) > MaxContextKeys {
		return nil, Errorf(CodeInvalidArgument, "keys names %d documents; the limit is %d. Ask for fewer, or omit keys to list the collection.",
			len(q.Keys), MaxContextKeys)
	}
	keys := make([]string, 0, len(q.Keys))
	named := make(map[string]bool, len(q.Keys))
	for _, key := range q.Keys {
		if err := checkStateKey(key); err != nil {
			return nil, err
		}
		if !named[key] {
			named[key] = true
			keys = append(keys, key)
		}
	}
	search, err := r.prepareSearch(ctx, MemoryQuery{
		Query: q.Query, Entity: q.Entity,
		Limit: clampLimit(q.MemoryLimit, 8, 50),
	})
	if err != nil {
		return nil, err
	}
	events, err := r.e.checkEventQuery(EventQuery{
		Session: q.Session, Entity: q.Entity,
		Limit: clampLimit(q.EventLimit, 10, 200),
	})
	if err != nil {
		return nil, err
	}
	stateLimit := clampLimit(q.StateLimit, 20, 200)

	out := &Context{Mode: search.mode, Notice: search.notice}
	err = r.view(func(st *state) {
		out.Seq = st.seq
		out.Memories = st.search(search)

		newestFirst, _ := st.listEvents(events)
		out.Events = make([]Event, len(newestFirst))
		for i, ev := range newestFirst {
			out.Events[len(newestFirst)-1-i] = ev
		}

		if len(keys) > 0 {
			for _, key := range keys {
				if cur := st.current(coll, key); cur != nil && !cur.Deleted {
					out.State = append(out.State, *cur)
				}
			}
		} else {
			out.State, _ = st.listState(coll, "", "", nil, stateLimit)
		}

		// Name the entities the bundle refers to, in order of first mention.
		seen := make(map[string]struct{})
		mention := func(id string) {
			if _, dup := seen[id]; dup || len(out.Entities) >= maxContextEntities {
				return
			}
			seen[id] = struct{}{}
			if ent := st.ents[id]; ent != nil {
				out.Entities = append(out.Entities, *ent)
			}
		}
		if q.Entity != nil {
			if id, ok := st.lookupRef(search.entity); ok {
				mention(id)
			}
		}
		for i := range out.Memories {
			for _, id := range out.Memories[i].Entities {
				mention(id)
			}
		}
		for i := range out.Events {
			for _, id := range out.Events[i].Entities {
				mention(id)
			}
		}
	})
	if err != nil {
		return nil, err
	}
	if out.Memories == nil {
		out.Memories = []MemoryHit{}
	}
	if out.State == nil {
		out.State = []StateDoc{}
	}
	if out.Entities == nil {
		out.Entities = []Entity{}
	}
	return out, nil
}

// LogPage is a run of consecutive log records.
type LogPage struct {
	Records []Record `json:"records" desc:"Records in log order."`
	NextSeq uint64   `json:"next_after_seq" desc:"Pass this as after_seq to continue reading where this page ended."`
	LastSeq uint64   `json:"last_seq" desc:"Sequence number of the newest record in the namespace. When next_after_seq equals it, you are caught up."`
}

// ReadLog returns up to limit log records with sequence numbers greater than
// afterSeq. The log is the namespace's complete, ordered history, so this is
// both its audit trail and its change feed: a consumer that remembers the
// last sequence number it processed can follow every change exactly once.
//
// Unless compaction is configured, the log holds everything that was ever
// written, including values that have since been deleted. With compaction,
// it starts at the oldest record still kept, and asking for anything before
// that is an error rather than a silent gap.
func (n *Namespace) ReadLog(afterSeq uint64, limit int) (*LogPage, error) {
	limit = clampLimit(limit, 100, 1000)
	page := &LogPage{Records: []Record{}, NextSeq: afterSeq}
	ns, err := n.e.open(n.name, false)
	if err != nil {
		return nil, err
	}
	if ns == nil {
		page.NextSeq = 0
		return page, nil
	}
	ns.mu.RLock()
	page.LastSeq = ns.st.seq
	ns.mu.RUnlock()
	if afterSeq > page.LastSeq {
		return nil, Errorf(CodeInvalidArgument, "after_seq %d is ahead of the latest write (%d)", afterSeq, page.LastSeq).
			With("latest_seq", page.LastSeq)
	}
	compacted := func() error {
		oldest := ns.log.First() + 1
		return Errorf(CodeInvalidArgument,
			"after_seq %d is before the oldest record namespace %q keeps (seq %d): earlier records were removed by compaction (%s). "+
				"To catch up, read the present state, which reports the seq it reflects (namespace_stats, context_get), "+
				"and continue with after_seq set to that seq.", afterSeq, n.name, oldest, n.e.retention()).
			With("oldest_seq", oldest).With("latest_seq", page.LastSeq)
	}
	if afterSeq < ns.log.First() {
		return nil, compacted()
	}
	// The record with sequence number s sits at log index s-1, so reading
	// "after seq a" starts at index a.
	err = ns.log.Read(afterSeq, limit, func(index uint64, payload []byte) error {
		if index >= page.LastSeq {
			return wal.ErrStop // durable but not yet applied; the next read will see it
		}
		var rec Record
		if err := json.Unmarshal(payload, &rec); err != nil {
			return err
		}
		page.Records = append(page.Records, rec)
		page.NextSeq = rec.Seq
		return nil
	})
	if err != nil {
		switch {
		case errors.Is(err, wal.ErrClosed):
			return nil, Errorf(CodeUnavailable, "namespace %q is closed", n.name)
		case errors.Is(err, wal.ErrCompacted):
			return nil, compacted()
		case errors.Is(err, wal.ErrCorrupt):
			return nil, damagedWhileOpen(n.name, err)
		}
		return nil, Errorf(CodeInternal, "cannot read the log of namespace %q: %v", n.name, err)
	}
	return page, nil
}
