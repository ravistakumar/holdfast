package engine

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	"github.com/ravistakumar/holdfast/internal/textindex"
	"github.com/ravistakumar/holdfast/internal/vector"
)

// Log record operations. Each names the kind of image in Record.Data.
const (
	OpNamespaceMeta = "namespace.meta" // metaImage: the namespace's vector space
	OpMemoryPut     = "memory.put"     // memoryImage: a memory, created or replaced
	OpMemoryDelete  = "memory.delete"  // idImage
	OpStatePut      = "state.put"      // StateDoc
	OpStateDelete   = "state.delete"   // StateDoc with deleted set (a tombstone)
	OpEventAppend   = "event.append"   // Event
	OpEntityPut     = "entity.put"     // Entity, created or replaced
	OpEntityMerge   = "entity.merge"   // mergeImage
	OpHistoryPurge  = "history.purge"  // purgeImage: values removed from the history (see purge.go)
)

// metaImage binds a namespace to one vector space. A later record with a
// different embedder or size starts a new, empty vector index: that is how
// re-embedding with a new model is expressed in the log.
type metaImage struct {
	Embedder string `json:"embedder,omitempty"`
	Dims     int    `json:"dims,omitempty"`
}

// memoryImage is a memory as logged: the public record plus its vector in a
// compact encoding.
type memoryImage struct {
	Memory
	Vec string `json:"vec,omitempty"`
}

type idImage struct {
	ID string `json:"id"`
}

// mergeImage records that entity From was folded into Into, and carries the
// surviving entity's complete new image.
type mergeImage struct {
	From string `json:"from"`
	Into Entity `json:"into"`
}

// docEntry is one state key: its latest version and a bounded tail of
// history. A deleted key keeps its entry (as a tombstone) so that versions
// keep counting up if the key is written again; a writer holding a version
// from before the delete can then never be mistaken for current.
type docEntry struct {
	cur     *StateDoc
	history []*StateDoc // oldest first, ends with cur
}

// state is everything a namespace holds in memory. It is a pure function of a
// log prefix: apply is the only code that changes it, and apply reads nothing
// but the record it is given and the state itself. No clock, no randomness,
// no I/O.
//
// Stored images are immutable. An update replaces the pointer rather than
// changing the object, so values handed to readers stay valid without
// copying.
type state struct {
	historyCap int

	seq       uint64    // sequence number of the last applied record
	createdAt time.Time // commit time of the first record
	lastTS    time.Time // commit time of the last record

	embedder string // vector space the namespace is bound to; "" if none yet
	dims     int

	mems      map[string]*Memory
	vecs      vector.Index  // nil until the namespace is bound to a vector space
	vecCfg    vector.Config // how vecs searches; see Options.ExactVectorSearch
	text      *textindex.Index
	memsByEnt map[string]map[string]struct{} // canonical entity ID -> memory IDs

	docs     map[string]map[string]*docEntry // collection -> key -> entry
	liveDocs int

	events    []*Event // ordered by (TS, Seq)
	eventByID map[string]*Event

	ents      map[string]*Entity
	names     map[string]string // nameKey(type, normalized name or alias) -> entity ID
	namesRev  uint64            // counts changes to names, so a caller can tell whether a lookup is still current
	redirects map[string]string // merged-away entity ID -> surviving entity ID

	purges uint64 // history.purge records applied
}

func newState(historyCap int) *state {
	if historyCap <= 0 {
		historyCap = defaultStateHistory
	}
	return &state{
		historyCap: historyCap,
		mems:       make(map[string]*Memory),
		text:       textindex.New(),
		memsByEnt:  make(map[string]map[string]struct{}),
		docs:       make(map[string]map[string]*docEntry),
		eventByID:  make(map[string]*Event),
		ents:       make(map[string]*Entity),
		names:      make(map[string]string),
		redirects:  make(map[string]string),
	}
}

// memoryPut is a decoded memory.put record: the memory and its vector.
type memoryPut struct {
	mem *Memory
	vec []float32
}

// decodeImage turns the data of a record into the value it describes and
// checks everything about it that does not depend on the state. It returns a
// *metaImage, *memoryPut, *idImage, *StateDoc, *Event, *Entity, *mergeImage or
// *purgeImage.
//
// This is the only place where logged bytes become values. The write path
// calls it on a record before appending it, so a record that cannot be read
// back is refused while it still can be; replay calls it on the same bytes
// afterwards.
func decodeImage(rec *Record) (any, error) {
	switch rec.Op {
	case OpNamespaceMeta:
		var img metaImage
		if err := json.Unmarshal(rec.Data, &img); err != nil {
			return nil, err
		}
		if img.Dims < 0 {
			return nil, fmt.Errorf("negative vector size %d", img.Dims)
		}
		return &img, nil
	case OpMemoryPut:
		var img memoryImage
		if err := json.Unmarshal(rec.Data, &img); err != nil {
			return nil, err
		}
		if img.ID == "" {
			return nil, fmt.Errorf("memory has no id")
		}
		vec, err := decodeVector(img.Vec)
		if err != nil {
			return nil, err
		}
		m := img.Memory
		m.Embedding = nil
		return &memoryPut{mem: &m, vec: vec}, nil
	case OpMemoryDelete:
		var img idImage
		if err := json.Unmarshal(rec.Data, &img); err != nil {
			return nil, err
		}
		return &img, nil
	case OpStatePut, OpStateDelete:
		var d StateDoc
		if err := json.Unmarshal(rec.Data, &d); err != nil {
			return nil, err
		}
		if d.Collection == "" || d.Key == "" {
			return nil, fmt.Errorf("state document has no collection or key")
		}
		return &d, nil
	case OpEventAppend:
		var ev Event
		if err := json.Unmarshal(rec.Data, &ev); err != nil {
			return nil, err
		}
		if ev.ID == "" {
			return nil, fmt.Errorf("event has no id")
		}
		return &ev, nil
	case OpEntityPut:
		var e Entity
		if err := json.Unmarshal(rec.Data, &e); err != nil {
			return nil, err
		}
		if e.ID == "" {
			return nil, fmt.Errorf("entity has no id")
		}
		return &e, nil
	case OpEntityMerge:
		var img mergeImage
		if err := json.Unmarshal(rec.Data, &img); err != nil {
			return nil, err
		}
		if img.From == "" || img.Into.ID == "" || img.From == img.Into.ID {
			return nil, fmt.Errorf("merge needs two different entity ids")
		}
		return &img, nil
	case OpHistoryPurge:
		var img purgeImage
		if err := json.Unmarshal(rec.Data, &img); err != nil {
			return nil, err
		}
		// Only the structure is checked here: what a request may name is
		// checked when the purge is requested, and those rules may change
		// without making old logs unreadable.
		if len(img.Targets) == 0 {
			return nil, fmt.Errorf("purge names no targets")
		}
		for i, t := range img.Targets {
			if !t.wellFormed() {
				return nil, fmt.Errorf("purge target %d does not name exactly one item", i)
			}
		}
		return &img, nil
	}
	return nil, fmt.Errorf("unknown operation; the log may have been written by a newer version of Holdfast")
}

// apply advances the state by one log record. Replay uses it; the write path
// decodes first (see batch.add) and then calls applyImage, which amounts to
// the same thing on the same bytes. That is what makes a restart
// indistinguishable from never having stopped.
func (s *state) apply(rec *Record) error {
	image, err := decodeImage(rec)
	if err != nil {
		return fmt.Errorf("record %d (%s): %w", rec.Seq, rec.Op, err)
	}
	return s.applyImage(rec, image)
}

// applyImage advances the state by one record whose data has been decoded
// into image. Each case checks before it changes anything, so a record that is
// refused leaves the state as it was.
func (s *state) applyImage(rec *Record, image any) error {
	if rec.Seq != s.seq+1 {
		return fmt.Errorf("record has sequence %d but %d was expected", rec.Seq, s.seq+1)
	}
	var err error
	switch img := image.(type) {
	case *metaImage:
		s.applyMeta(img)
	case *memoryPut:
		err = s.applyMemoryPut(img)
	case *idImage:
		s.applyMemoryDelete(img)
	case *StateDoc:
		s.applyState(img)
	case *Event:
		err = s.applyEvent(img)
	case *Entity:
		s.putEntity(img)
	case *mergeImage:
		s.applyEntityMerge(img)
	case *purgeImage:
		s.applyPurge(img)
	default:
		err = fmt.Errorf("no decoded image")
	}
	if err != nil {
		return fmt.Errorf("record %d (%s): %w", rec.Seq, rec.Op, err)
	}
	if s.seq == 0 {
		s.createdAt = rec.TS
	}
	s.seq, s.lastTS = rec.Seq, rec.TS
	return nil
}

func (s *state) applyMeta(img *metaImage) {
	if img.Embedder != s.embedder || img.Dims != s.dims || s.vecs == nil {
		// A new vector space: vectors from the old one are not comparable
		// with it, so the index starts over. The memories themselves stay.
		s.vecs = nil
		if img.Dims > 0 {
			s.vecs = vector.NewIVF(img.Dims, s.vecCfg)
		}
	}
	s.embedder, s.dims = img.Embedder, img.Dims
}

func (s *state) applyMemoryPut(img *memoryPut) error {
	m, vec := img.mem, img.vec
	if vec != nil {
		if s.vecs == nil {
			return fmt.Errorf("memory %s has a vector but the namespace has no vector space", m.ID)
		}
		if len(vec) != s.vecs.Dims() {
			return fmt.Errorf("memory %s has a vector of %d numbers but the namespace's vector space has %d", m.ID, len(vec), s.vecs.Dims())
		}
	}
	if old := s.mems[m.ID]; old != nil {
		s.unlinkMemory(old)
	}
	if vec != nil {
		if err := s.vecs.Upsert(m.ID, vec); err != nil {
			return fmt.Errorf("memory %s: %w", m.ID, err)
		}
	} else if s.vecs != nil {
		s.vecs.Delete(m.ID)
	}
	s.mems[m.ID] = m
	s.text.Upsert(m.ID, m.Content)
	for _, e := range m.Entities {
		s.link(s.canon(e), m.ID)
	}
	return nil
}

func (s *state) applyMemoryDelete(img *idImage) {
	old := s.mems[img.ID]
	if old == nil {
		return
	}
	s.unlinkMemory(old)
	delete(s.mems, img.ID)
	s.text.Delete(img.ID)
	if s.vecs != nil {
		s.vecs.Delete(img.ID)
	}
}

func (s *state) link(entityID, memoryID string) {
	set := s.memsByEnt[entityID]
	if set == nil {
		set = make(map[string]struct{})
		s.memsByEnt[entityID] = set
	}
	set[memoryID] = struct{}{}
}

func (s *state) unlinkMemory(m *Memory) {
	for _, e := range m.Entities {
		c := s.canon(e)
		if set := s.memsByEnt[c]; set != nil {
			delete(set, m.ID)
			if len(set) == 0 {
				delete(s.memsByEnt, c)
			}
		}
	}
}

func (s *state) applyState(d *StateDoc) {
	coll := s.docs[d.Collection]
	if coll == nil {
		coll = make(map[string]*docEntry)
		s.docs[d.Collection] = coll
	}
	entry := coll[d.Key]
	if entry == nil {
		entry = &docEntry{}
		coll[d.Key] = entry
	}
	wasLive := entry.cur != nil && !entry.cur.Deleted
	switch {
	case !wasLive && !d.Deleted:
		s.liveDocs++
	case wasLive && d.Deleted:
		s.liveDocs--
	}
	entry.cur = d
	if d.Deleted {
		// A delete erases the key's earlier versions too: what was deleted
		// must not stay readable through state_history, nor be carried into
		// snapshots, where compaction could never remove it.
		entry.history = nil
	}
	entry.history = append(entry.history, d)
	if extra := len(entry.history) - s.historyCap; extra > 0 {
		// Copy rather than reslice, so trimmed versions can be collected.
		entry.history = append([]*StateDoc(nil), entry.history[extra:]...)
	}
}

// eventBefore orders events by when they happened, then by when they were
// recorded.
func eventBefore(a, b *Event) bool {
	if !a.TS.Equal(b.TS) {
		return a.TS.Before(b.TS)
	}
	return a.Seq < b.Seq
}

func (s *state) applyEvent(e *Event) error {
	if _, dup := s.eventByID[e.ID]; dup {
		return fmt.Errorf("event %s already exists", e.ID)
	}
	s.eventByID[e.ID] = e
	n := len(s.events)
	if n == 0 || !eventBefore(e, s.events[n-1]) {
		s.events = append(s.events, e) // the common case: events arrive in order
		return nil
	}
	// A backfilled event: insert at its place in the timeline.
	i := sort.Search(n, func(i int) bool { return eventBefore(e, s.events[i]) })
	s.events = append(s.events, nil)
	copy(s.events[i+1:], s.events[i:])
	s.events[i] = e
	return nil
}

func nameKey(typ, normalized string) string { return typ + "\x00" + normalized }

// entityKeys lists the name-index keys an entity occupies. A purged entity
// occupies none: nothing resolves to it by name.
func entityKeys(e *Entity) []string {
	if e.Purged {
		return nil
	}
	keys := make([]string, 0, 1+len(e.Aliases))
	keys = append(keys, nameKey(e.Type, normalizeName(e.Name)))
	for _, a := range e.Aliases {
		keys = append(keys, nameKey(e.Type, normalizeName(a)))
	}
	return keys
}

func (s *state) dropEntityKeys(e *Entity) {
	for _, k := range entityKeys(e) {
		if s.names[k] == e.ID {
			delete(s.names, k)
		}
	}
}

func (s *state) putEntity(e *Entity) {
	s.namesRev++
	if old := s.ents[e.ID]; old != nil {
		s.dropEntityKeys(old)
	}
	s.ents[e.ID] = e
	for _, k := range entityKeys(e) {
		// Staging rejects a name that already belongs to another entity. If
		// one slips through anyway, the later record wins; refusing to apply
		// a durable record would make the namespace unreadable.
		s.names[k] = e.ID
	}
}

func (s *state) applyEntityMerge(img *mergeImage) {
	from, into := img.From, img.Into.ID
	if old := s.ents[from]; old != nil {
		s.dropEntityKeys(old)
		delete(s.ents, from)
	}
	s.putEntity(&img.Into)

	// Everything that pointed at the merged entity now resolves to the
	// survivor. Redirects are kept one hop deep, so canon never has to chase
	// a chain.
	s.redirects[from] = into
	for k, v := range s.redirects {
		if v == from {
			s.redirects[k] = into
		}
	}
	if moved := s.memsByEnt[from]; moved != nil {
		for id := range moved {
			s.link(into, id)
		}
		delete(s.memsByEnt, from)
	}
}

// canon maps an entity ID to the ID of the entity it was merged into, or
// returns it unchanged.
func (s *state) canon(id string) string {
	if to, ok := s.redirects[id]; ok {
		return to
	}
	return id
}

// canonIDs returns ids with merged entities replaced by their survivors and
// duplicates removed. The input is returned as is when nothing changes, which
// is nearly always.
func (s *state) canonIDs(ids []string) []string {
	changed := false
	for _, id := range ids {
		if _, ok := s.redirects[id]; ok {
			changed = true
			break
		}
	}
	if !changed {
		return ids
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		c := s.canon(id)
		if _, dup := seen[c]; !dup {
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	return out
}

// memoryOut returns the memory as readers should see it: a copy whose entity
// links reflect any merges since it was written.
func (s *state) memoryOut(m *Memory, withEmbedding bool) Memory {
	out := *m
	out.Entities = s.canonIDs(m.Entities)
	if withEmbedding && s.vecs != nil {
		if v, ok := s.vecs.Get(m.ID); ok {
			out.Embedding = v
		}
	}
	return out
}

func (s *state) eventOut(e *Event) Event {
	out := *e
	out.Entities = s.canonIDs(e.Entities)
	return out
}

// hasEntity reports whether the event involves the (canonical) entity.
func (s *state) eventHasEntity(e *Event, entityID string) bool {
	for _, id := range e.Entities {
		if s.canon(id) == entityID {
			return true
		}
	}
	return false
}

func (s *state) stats(name string) NamespaceStats {
	st := NamespaceStats{
		Name:       name,
		Exists:     s.seq > 0,
		Seq:        s.seq,
		Memories:   len(s.mems),
		StateDocs:  s.liveDocs,
		Events:     len(s.events),
		Entities:   len(s.ents),
		Embedder:   s.embedder,
		Dimensions: s.dims,
		Purges:     s.purges,
	}
	if s.seq > 0 {
		ts := s.lastTS
		st.UpdatedAt = &ts
	}
	for coll, docs := range s.docs {
		n := 0
		for _, entry := range docs {
			if !entry.cur.Deleted {
				n++
			}
		}
		if n > 0 {
			if st.Collections == nil {
				st.Collections = make(map[string]int)
			}
			st.Collections[coll] = n
		}
	}
	return st
}
