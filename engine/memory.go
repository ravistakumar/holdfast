package engine

import (
	"context"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ravistakumar/holdfast/internal/filter"
	"github.com/ravistakumar/holdfast/internal/ulid"
	"github.com/ravistakumar/holdfast/internal/vector"
)

// MemoryInput describes a memory to store.
type MemoryInput struct {
	Content   string         `json:"content" desc:"The text to remember. One self-contained statement per memory recalls best."`
	Kind      string         `json:"kind,omitempty" desc:"Free-form label for filtering, for example fact, preference, decision, episode or summary."`
	Metadata  map[string]any `json:"metadata,omitempty" desc:"Arbitrary JSON object stored with the memory. Search filters match against it."`
	Entities  []EntityRef    `json:"entities,omitempty" desc:"Entities this memory is about, each given as {id} or {type, name}. Named entities that do not exist yet are created."`
	Source    string         `json:"source,omitempty" desc:"Where this came from, for example an event ID or a URL."`
	ID        string         `json:"id,omitempty" desc:"Optional ID of your choosing, to make retries safe: adding an ID that exists fails with already_exists. Generated when omitted."`
	Embedding []float32      `json:"embedding,omitempty" desc:"Advanced: a precomputed embedding to store instead of having the server embed the content. Must have the namespace's vector size, which on a server with an embedder is that embedder's; at most 16384 dimensions."`
}

// MemoryPatch describes changes to a memory. Nil fields are left as they are.
type MemoryPatch struct {
	ID            string         `json:"id" desc:"ID of the memory to change."`
	Content       *string        `json:"content,omitempty" desc:"New text. The memory is re-embedded."`
	Kind          *string        `json:"kind,omitempty" desc:"New kind label."`
	Metadata      map[string]any `json:"metadata,omitempty" desc:"New metadata. Replaces the old object unless merge_metadata is true."`
	MergeMetadata bool           `json:"merge_metadata,omitempty" desc:"Merge metadata into the existing object (JSON merge patch: null removes a key) instead of replacing it."`
	Entities      *[]EntityRef   `json:"entities,omitempty" desc:"New list of linked entities. Replaces the old list."`
	Source        *string        `json:"source,omitempty" desc:"New source."`
	Embedding     []float32      `json:"embedding,omitempty" desc:"Advanced: a precomputed embedding for the new content."`
}

// MemoryQuery describes a memory search.
type MemoryQuery struct {
	Query            string         `json:"query,omitempty" desc:"What to look for, in natural language. Omit to list the most recent memories."`
	Limit            int            `json:"limit,omitempty" desc:"Maximum number of memories to return." default:"10" min:"1" max:"100"`
	Mode             string         `json:"mode,omitempty" desc:"Ranking method. hybrid fuses meaning and keywords and is right for almost every query; vector ranks by embedding similarity only; text by keywords only; recent lists newest first and ignores the query." enum:"hybrid,vector,text,recent" default:"hybrid"`
	Kind             string         `json:"kind,omitempty" desc:"Only memories with this kind."`
	Entity           *EntityRef     `json:"entity,omitempty" desc:"Only memories linked to this entity, given as {id} or {type, name}."`
	Filter           map[string]any `json:"filter,omitempty" desc:"Only memories whose metadata matches, for example {\"project\": \"atlas\", \"priority\": {\"$gte\": 2}}. Operators: $eq $ne $gt $gte $lt $lte $in $nin $exists $and $or $not."`
	Since            *time.Time     `json:"since,omitempty" desc:"Only memories created at or after this time (RFC 3339)."`
	Until            *time.Time     `json:"until,omitempty" desc:"Only memories created before this time (RFC 3339)."`
	MinSimilarity    *float64       `json:"min_similarity,omitempty" desc:"Drop results whose embedding similarity to the query (vector_score) is below this value. Useful values depend on the embedder." min:"-1" max:"1"`
	IncludeEmbedding bool           `json:"include_embedding,omitempty" desc:"Include each memory's embedding vector in the response."`
	Vector           []float32      `json:"vector,omitempty" desc:"Advanced: a precomputed query embedding, used instead of embedding the query text."`
}

// MemorySearchResult is the answer to a memory search.
type MemorySearchResult struct {
	Memories []MemoryHit `json:"memories" desc:"Matching memories, best first."`
	Mode     string      `json:"mode" desc:"How the results were actually ranked: hybrid, vector, text or recent."`
	Notice   string      `json:"notice,omitempty" desc:"Present when the search could not run as requested, for example when vector search is unavailable. Explains why and what to do."`
}

func (e *Engine) checkRef(ref *EntityRef) error {
	if ref.ID != "" {
		return checkID("entity id", ref.ID)
	}
	if ref.Type == "" || ref.Name == "" {
		return Errorf(CodeInvalidArgument, "an entity reference needs either id, or both type and name")
	}
	ref.Type = normType(ref.Type)
	return checkEntityName(ref.Type, ref.Name)
}

func (e *Engine) checkRefs(refs []EntityRef) error {
	if len(refs) > e.limits.MaxRefs {
		return Errorf(CodeInvalidArgument, "%d entities given; the limit is %d", len(refs), e.limits.MaxRefs)
	}
	for i := range refs {
		if err := e.checkRef(&refs[i]); err != nil {
			return err
		}
	}
	return nil
}

func (e *Engine) checkContent(content string) error {
	if strings.TrimSpace(content) == "" {
		return Errorf(CodeInvalidArgument, "content is required")
	}
	if len(content) > e.limits.MaxContentBytes {
		return Errorf(CodePayloadTooLarge, "content is %d bytes; the limit is %d. Split long text into several memories.",
			len(content), e.limits.MaxContentBytes)
	}
	if !utf8.ValidString(content) {
		return Errorf(CodeInvalidArgument, "content is not valid UTF-8")
	}
	return nil
}

// MaxEmbeddingDims bounds the size of a client-supplied embedding. The widest
// common embedding models produce a few thousand dimensions; this leaves room
// for larger ones while keeping one vector to 64 KiB, the size of the largest
// memory text.
const MaxEmbeddingDims = 16384

func checkEmbedding(v []float32) error {
	if len(v) == 0 {
		return nil
	}
	if len(v) > MaxEmbeddingDims {
		return Errorf(CodeInvalidArgument, "embedding has %d dimensions; the limit is %d", len(v), MaxEmbeddingDims)
	}
	if err := vector.Validate(v); err != nil {
		return Errorf(CodeInvalidArgument, "embedding is not valid: %v", err)
	}
	return nil
}

func (e *Engine) checkMemoryInput(in *MemoryInput) error {
	if err := e.checkContent(in.Content); err != nil {
		return err
	}
	if in.ID != "" {
		if err := checkID("id", in.ID); err != nil {
			return err
		}
	}
	if err := checkText("kind", in.Kind, maxLabelBytes, false); err != nil {
		return err
	}
	if err := checkText("source", in.Source, maxKeyBytes, false); err != nil {
		return err
	}
	if err := checkObject("metadata", in.Metadata, e.limits.MaxMetadataBytes); err != nil {
		return err
	}
	if err := e.checkRefs(in.Entities); err != nil {
		return err
	}
	return checkEmbedding(in.Embedding)
}

// embedderMismatch explains why a namespace's vectors and the server's
// embedder cannot be used together, and how to fix it.
func embedderMismatch(namespace, bound, current string) *Error {
	return Errorf(CodeFailedPrecondition,
		"namespace %q holds vectors from embedder %q, but this server embeds with %q, and vectors from different embedders cannot be compared. "+
			"Run namespace_reembed to rebuild the namespace's vectors with the current embedder, or restart the server with the original one.",
		namespace, bound, current).With("namespace_embedder", bound).With("server_embedder", current)
}

// embedFor embeds texts for storage in ns using the server's embedder. It
// returns nil if no embedder is configured. It must be called without holding
// any lock: an embedder may be a slow network service.
func (e *Engine) embedFor(ctx context.Context, ns *namespace, texts []string) ([][]float32, error) {
	emb := e.opts.Embedder
	if emb == nil || len(texts) == 0 {
		return nil, nil
	}
	ns.mu.RLock()
	bound, dims := ns.st.embedder, ns.st.dims
	ns.mu.RUnlock()
	if dims > 0 && bound != emb.ID() {
		return nil, embedderMismatch(ns.name, bound, emb.ID())
	}
	return e.embed(ctx, texts)
}

// embed runs the configured embedder and checks what it returns.
func (e *Engine) embed(ctx context.Context, texts []string) ([][]float32, error) {
	emb := e.opts.Embedder
	vecs, err := emb.Embed(ctx, texts)
	if err != nil {
		return nil, Errorf(CodeUnavailable, "embedding failed: %v", err).With("embedder", emb.ID())
	}
	if len(vecs) != len(texts) {
		return nil, Errorf(CodeInternal, "embedder %q returned %d vectors for %d texts", emb.ID(), len(vecs), len(texts))
	}
	for i, v := range vecs {
		if err := vector.Validate(v); err != nil {
			return nil, Errorf(CodeInternal, "embedder %q returned an unusable vector: %v", emb.ID(), err)
		}
		vecs[i] = vector.Normalize(v)
	}
	return vecs, nil
}

// stageVector checks that vec may be stored in this namespace. The first
// vector binds the namespace to a vector space, which is itself a logged
// record.
func (b *batch) stageVector(vec []float32, fromServer bool) error {
	source := b.ns.eng.embedderID()
	if source == "" {
		source = "external" // vectors supplied by clients; the server cannot make more
	}
	bound, dims := b.st.embedder, b.st.dims
	if b.meta != nil {
		bound, dims = b.meta.Embedder, b.meta.Dims
	}
	if dims == 0 {
		// The first vector decides the namespace's vector space. Where the
		// server embeds, later writes will carry its embedder's vectors, so a
		// client's vector of another size would bind the namespace to a space
		// the server can never write into again.
		if emb := b.ns.eng.opts.Embedder; emb != nil && !fromServer {
			if want := emb.Dims(); want > 0 && len(vec) != want {
				return Errorf(CodeInvalidArgument,
					"embedding has %d dimensions, but this server embeds with %q, which produces %d, and a namespace holds vectors of one size. "+
						"Send %d-dimensional vectors from the same model, leave embedding out to have the server embed the text, "+
						"or run the server without an embedder (HOLDFAST_EMBEDDER=none) to store only vectors of your own.",
					len(vec), emb.ID(), want, want).With("expected_dimensions", want)
			}
		}
		b.meta = &metaImage{Embedder: source, Dims: len(vec)}
		return b.add(OpNamespaceMeta, b.meta)
	}
	if fromServer && bound != source {
		return embedderMismatch(b.ns.name, bound, source)
	}
	if len(vec) != dims {
		if fromServer {
			return Errorf(CodeFailedPrecondition,
				"the embedder returned %d-dimensional vectors, but namespace %q stores %d-dimensional ones; run namespace_reembed",
				len(vec), b.ns.name, dims)
		}
		return Errorf(CodeInvalidArgument, "embedding has %d dimensions; namespace %q stores %d-dimensional vectors",
			len(vec), b.ns.name, dims)
	}
	return nil
}

// AddMemory stores one memory.
func (n *Namespace) AddMemory(ctx context.Context, in MemoryInput) (*Memory, error) {
	out, err := n.AddMemories(ctx, []MemoryInput{in})
	if err != nil {
		return nil, err
	}
	return &out[0], nil
}

// AddMemories stores several memories with one embedding call and one disk
// sync. Either all inputs are valid and all are written, or none is.
func (n *Namespace) AddMemories(ctx context.Context, inputs []MemoryInput) ([]Memory, error) {
	e := n.e
	if len(inputs) == 0 {
		return nil, Errorf(CodeInvalidArgument, "at least one memory is required")
	}
	if len(inputs) > e.limits.MaxBatch {
		return nil, Errorf(CodePayloadTooLarge, "%d memories in one call; the limit is %d", len(inputs), e.limits.MaxBatch)
	}
	inputs = append([]MemoryInput(nil), inputs...) // validation normalizes; leave the caller's slice alone
	for i := range inputs {
		inputs[i].Entities = append([]EntityRef(nil), inputs[i].Entities...)
		if err := e.checkMemoryInput(&inputs[i]); err != nil {
			return nil, itemError(err, i, len(inputs))
		}
	}
	ns, err := e.open(n.name, true)
	if err != nil {
		return nil, err
	}

	// Embed before taking the write lock.
	vecs := make([][]float32, len(inputs))
	fromServer := make([]bool, len(inputs))
	var texts []string
	var slots []int
	for i := range inputs {
		if len(inputs[i].Embedding) > 0 {
			vecs[i] = vector.Normalize(inputs[i].Embedding)
		} else {
			texts = append(texts, inputs[i].Content)
			slots = append(slots, i)
		}
	}
	embedded, err := e.embedFor(ctx, ns, texts)
	if err != nil {
		return nil, err
	}
	for j, i := range slots {
		if embedded != nil {
			vecs[i], fromServer[i] = embedded[j], true
		}
	}

	w := ns.lockWrites()
	defer w.unlock()
	b, err := ns.begin(ctx)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(inputs))
	taken := make(map[string]struct{}, len(inputs))
	for i := range inputs {
		in := &inputs[i]
		id := in.ID
		if id == "" {
			id = ulid.New("mem", b.ts)
		} else if _, dup := taken[id]; dup || b.st.mems[id] != nil {
			return nil, itemError(Errorf(CodeAlreadyExists, "memory %q already exists", id).With("id", id), i, len(inputs))
		}
		taken[id] = struct{}{}
		if vecs[i] != nil {
			if err := b.stageVector(vecs[i], fromServer[i]); err != nil {
				return nil, itemError(err, i, len(inputs))
			}
		}
		ents, err := b.resolveRefs(in.Entities)
		if err != nil {
			return nil, itemError(err, i, len(inputs))
		}
		img := memoryImage{
			Memory: Memory{
				ID: id, Content: in.Content, Kind: in.Kind, Metadata: in.Metadata,
				Entities: ents, Source: in.Source,
				CreatedAt: b.ts, UpdatedAt: b.ts, Seq: b.nextSeq(),
			},
			Vec: encodeVector(vecs[i]),
		}
		if err := b.add(OpMemoryPut, img); err != nil {
			return nil, itemError(err, i, len(inputs))
		}
		ids[i] = id
	}
	if err := b.commit(); err != nil {
		return nil, err
	}
	out := make([]Memory, len(ids))
	for i, id := range ids {
		out[i] = ns.st.memoryOut(ns.st.mems[id], false)
	}
	if err := w.durable(); err != nil {
		return nil, err
	}
	return out, nil
}

// itemError says which item of a batch an error is about.
func itemError(err error, i, n int) error {
	if n <= 1 {
		return err
	}
	e := AsError(err)
	out := *e
	out.Details = make(map[string]any, len(e.Details)+1)
	for k, v := range e.Details {
		out.Details[k] = v
	}
	out.Details["index"] = i
	return &out
}

// UpdateMemory changes a memory in place, keeping its ID and creation time.
func (n *Namespace) UpdateMemory(ctx context.Context, p MemoryPatch) (*Memory, error) {
	e := n.e
	if err := checkID("id", p.ID); err != nil {
		return nil, err
	}
	if p.Content != nil {
		if err := e.checkContent(*p.Content); err != nil {
			return nil, err
		}
	} else if len(p.Embedding) > 0 {
		return nil, Errorf(CodeInvalidArgument, "embedding can only be given together with content")
	}
	if p.Kind != nil {
		if err := checkText("kind", *p.Kind, maxLabelBytes, false); err != nil {
			return nil, err
		}
	}
	if p.Source != nil {
		if err := checkText("source", *p.Source, maxKeyBytes, false); err != nil {
			return nil, err
		}
	}
	if err := checkEmbedding(p.Embedding); err != nil {
		return nil, err
	}
	var refs []EntityRef
	if p.Entities != nil {
		refs = append(refs, *p.Entities...)
		if err := e.checkRefs(refs); err != nil {
			return nil, err
		}
	}
	notFound := Errorf(CodeNotFound, "memory %q does not exist", p.ID)
	ns, err := e.open(n.name, false)
	if err != nil {
		return nil, err
	}
	if ns == nil {
		return nil, notFound
	}

	// New content needs a new vector. Embed before taking the write lock.
	var vec []float32
	fromServer := false
	if p.Content != nil {
		if len(p.Embedding) > 0 {
			vec = vector.Normalize(p.Embedding)
		} else {
			embedded, err := e.embedFor(ctx, ns, []string{*p.Content})
			if err != nil {
				return nil, err
			}
			if embedded != nil {
				vec, fromServer = embedded[0], true
			}
		}
	}

	w := ns.lockWrites()
	defer w.unlock()
	b, err := ns.begin(ctx)
	if err != nil {
		return nil, err
	}
	old := b.st.mems[p.ID]
	if old == nil {
		return nil, notFound
	}
	next := *old
	next.UpdatedAt = b.ts
	if p.Content != nil {
		next.Content = *p.Content
		if vec != nil {
			if err := b.stageVector(vec, fromServer); err != nil {
				return nil, err
			}
		}
		// With no way to embed the new text, the memory keeps no vector: a
		// vector describing the old text would be worse than none.
	} else if b.st.vecs != nil {
		vec, _ = b.st.vecs.Get(p.ID) // unchanged content keeps its vector
	}
	if p.Kind != nil {
		next.Kind = *p.Kind
	}
	if p.Source != nil {
		next.Source = *p.Source
	}
	if p.Metadata != nil {
		if p.MergeMetadata {
			next.Metadata = mergePatch(old.Metadata, p.Metadata)
		} else {
			next.Metadata = p.Metadata
		}
		if err := checkObject("metadata", next.Metadata, e.limits.MaxMetadataBytes); err != nil {
			return nil, err
		}
	}
	if p.Entities != nil {
		if next.Entities, err = b.resolveRefs(refs); err != nil {
			return nil, err
		}
	}
	next.Seq = b.nextSeq()
	if err := b.add(OpMemoryPut, memoryImage{Memory: next, Vec: encodeVector(vec)}); err != nil {
		return nil, err
	}
	if err := b.commit(); err != nil {
		return nil, err
	}
	out := ns.st.memoryOut(ns.st.mems[p.ID], false)
	if err := w.durable(); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteMemory removes a memory and reports whether it existed. The memory
// stops appearing in reads at once; its bytes stay in the log, where time
// travel can still reach them, until the log is compacted.
func (n *Namespace) DeleteMemory(ctx context.Context, id string) (bool, error) {
	if err := checkID("id", id); err != nil {
		return false, err
	}
	ns, err := n.e.open(n.name, false)
	if err != nil || ns == nil {
		return false, err
	}
	w := ns.lockWrites()
	defer w.unlock()
	b, err := ns.begin(ctx)
	if err != nil {
		return false, err
	}
	if b.st.mems[id] == nil {
		return false, nil
	}
	if err := b.add(OpMemoryDelete, idImage{ID: id}); err != nil {
		return false, err
	}
	if err := b.commit(); err != nil {
		return false, err
	}
	return true, w.durable()
}

// GetMemory returns one memory by ID.
func (r *Reader) GetMemory(id string, withEmbedding bool) (*Memory, error) {
	if err := checkID("id", id); err != nil {
		return nil, err
	}
	var out *Memory
	err := r.view(func(st *state) {
		if m := st.mems[id]; m != nil {
			c := st.memoryOut(m, withEmbedding)
			out = &c
		}
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, Errorf(CodeNotFound, "memory %q does not exist", id)
	}
	return out, nil
}

// Search modes.
const (
	ModeHybrid = "hybrid"
	ModeVector = "vector"
	ModeText   = "text"
	ModeRecent = "recent"
)

const (
	defaultSearchLimit = 10
	maxSearchLimit     = 100
	// rrfK is the constant of Reciprocal Rank Fusion. 60 is the value from
	// the original paper and the one nearly every implementation uses.
	rrfK = 60
)

// memSearch is a validated search, ready to run against a state.
type memSearch struct {
	query            string
	qv               []float32 // unit-length query vector, or nil
	mode             string
	limit            int
	kind             string
	entity           *EntityRef
	filter           *filter.Filter
	since, until     *time.Time
	minSim           *float64
	includeEmbedding bool
	notice           string
}

// prepareSearch validates a query and does the slow part, embedding it,
// before any lock is taken.
func (r *Reader) prepareSearch(ctx context.Context, q MemoryQuery) (*memSearch, error) {
	e := r.e
	s := &memSearch{
		query:            strings.TrimSpace(q.Query),
		limit:            clampLimit(q.Limit, defaultSearchLimit, maxSearchLimit),
		kind:             q.Kind,
		since:            q.Since,
		until:            q.Until,
		minSim:           q.MinSimilarity,
		includeEmbedding: q.IncludeEmbedding,
	}
	switch q.Mode {
	case "", ModeHybrid, ModeVector, ModeText, ModeRecent:
	default:
		return nil, Errorf(CodeInvalidArgument, "mode %q is not valid; use hybrid, vector, text or recent", q.Mode)
	}
	if len(s.query) > e.limits.MaxContentBytes {
		return nil, Errorf(CodePayloadTooLarge, "query is %d bytes; the limit is %d", len(s.query), e.limits.MaxContentBytes)
	}
	if s.minSim != nil && (*s.minSim < -1 || *s.minSim > 1) {
		return nil, Errorf(CodeInvalidArgument, "min_similarity must be between -1 and 1")
	}
	if q.Entity != nil {
		ref := *q.Entity
		if err := e.checkRef(&ref); err != nil {
			return nil, err
		}
		s.entity = &ref
	}
	f, err := filter.Parse(q.Filter)
	if err != nil {
		return nil, Errorf(CodeInvalidArgument, "filter is not valid: %v", err)
	}
	s.filter = f
	if err := checkEmbedding(q.Vector); err != nil {
		return nil, err
	}

	var bound string
	var dims int
	if err := r.view(func(st *state) { bound, dims = st.embedder, st.dims }); err != nil {
		return nil, err
	}

	wantsVector := q.Mode == "" || q.Mode == ModeHybrid || q.Mode == ModeVector
	var unavailable string // why there is no query vector, if there is none
	switch {
	case !wantsVector:
	case len(q.Vector) > 0:
		switch {
		case dims == 0:
			unavailable = "this namespace has no vectors yet"
		case len(q.Vector) != dims:
			return nil, Errorf(CodeInvalidArgument, "vector has %d dimensions; this namespace stores %d-dimensional vectors", len(q.Vector), dims)
		default:
			s.qv = vector.Normalize(q.Vector)
		}
	case s.query == "":
		unavailable = "no query was given"
	case e.opts.Embedder == nil:
		unavailable = "no embedder is configured on this server"
		if dims > 0 {
			// The namespace was embedded once, so the caller may well expect
			// search by meaning: say why it is not happening.
			s.notice = "Vector search is off: " + unavailable + ", although this namespace has vectors. Results are keyword matches only."
		}
	case dims == 0:
		unavailable = "this namespace has no vectors yet"
	case bound != e.embedderID():
		unavailable = "this namespace's vectors come from embedder \"" + bound + "\" but the server embeds with \"" +
			e.embedderID() + "\"; run namespace_reembed to rebuild them"
		s.notice = "Vector search is off: " + unavailable + ". Results are keyword matches only."
	default:
		vecs, err := e.embed(ctx, []string{s.query})
		if err != nil {
			return nil, err
		}
		if len(vecs[0]) != dims {
			return nil, Errorf(CodeFailedPrecondition,
				"the embedder returned a %d-dimensional vector, but this namespace stores %d-dimensional ones; run namespace_reembed", len(vecs[0]), dims)
		}
		s.qv = vecs[0]
	}

	switch q.Mode {
	case ModeRecent:
		s.mode = ModeRecent
	case ModeText:
		if s.query == "" {
			return nil, Errorf(CodeInvalidArgument, "mode text needs a query")
		}
		s.mode = ModeText
	case ModeVector:
		if s.qv == nil {
			return nil, Errorf(CodeFailedPrecondition, "vector search is not available: %s. Use mode hybrid or text instead.", unavailable)
		}
		s.mode = ModeVector
	default:
		switch {
		case s.qv != nil && s.query != "":
			s.mode = ModeHybrid
		case s.qv != nil:
			s.mode = ModeVector
		case s.query != "":
			s.mode = ModeText
		default:
			s.mode = ModeRecent
		}
	}
	return s, nil
}

// SearchMemories finds memories by meaning, by keywords, or both.
func (r *Reader) SearchMemories(ctx context.Context, q MemoryQuery) (*MemorySearchResult, error) {
	s, err := r.prepareSearch(ctx, q)
	if err != nil {
		return nil, err
	}
	res := &MemorySearchResult{Mode: s.mode, Notice: s.notice}
	if err := r.view(func(st *state) { res.Memories = st.search(s) }); err != nil {
		return nil, err
	}
	if res.Memories == nil {
		res.Memories = []MemoryHit{}
	}
	return res, nil
}

// search runs a prepared search. Filters are applied before ranking, so a
// selective filter never starves the result of matches.
func (s *state) search(q *memSearch) []MemoryHit {
	var members map[string]struct{} // memories linked to the entity filter
	if q.entity != nil {
		id, ok := s.lookupRef(q.entity)
		if !ok {
			return nil
		}
		if members = s.memsByEnt[id]; len(members) == 0 {
			return nil
		}
	}
	allow := func(id string) bool {
		m := s.mems[id]
		if m == nil {
			return false
		}
		if members != nil {
			if _, ok := members[id]; !ok {
				return false
			}
		}
		if q.kind != "" && m.Kind != q.kind {
			return false
		}
		if q.since != nil && m.CreatedAt.Before(*q.since) {
			return false
		}
		if q.until != nil && !m.CreatedAt.Before(*q.until) {
			return false
		}
		return q.filter == nil || q.filter.Match(m.Metadata)
	}
	if members == nil && q.kind == "" && q.since == nil && q.until == nil && q.filter == nil {
		allow = nil // nothing to filter on: let the indexes skip the per-candidate call
	}
	f64 := func(v float64) *float64 { return &v }

	type scored struct {
		id     string
		score  float64
		vector *float64
		text   *float64
	}
	var ranked []scored

	switch q.mode {
	case ModeRecent:
		var picked []*Memory
		visit := func(id string) {
			if allow == nil || allow(id) {
				picked = append(picked, s.mems[id])
			}
		}
		if members != nil {
			for id := range members {
				visit(id)
			}
		} else {
			for id := range s.mems {
				visit(id)
			}
		}
		sort.Slice(picked, func(i, j int) bool {
			if !picked[i].CreatedAt.Equal(picked[j].CreatedAt) {
				return picked[i].CreatedAt.After(picked[j].CreatedAt)
			}
			return picked[i].ID > picked[j].ID
		})
		if len(picked) > q.limit {
			picked = picked[:q.limit]
		}
		out := make([]MemoryHit, len(picked))
		for i, m := range picked {
			out[i] = MemoryHit{Memory: s.memoryOut(m, q.includeEmbedding)}
		}
		return out

	case ModeVector:
		if s.vecs == nil {
			return nil
		}
		for _, h := range s.vecs.Search(q.qv, q.limit, allow) {
			ranked = append(ranked, scored{id: h.ID, score: float64(h.Score), vector: f64(float64(h.Score))})
		}

	case ModeText:
		for _, h := range s.text.Search(q.query, q.limit, allow) {
			ranked = append(ranked, scored{id: h.ID, score: h.Score, text: f64(h.Score)})
		}

	case ModeHybrid:
		// Reciprocal Rank Fusion: each list votes 1/(k+rank) for its
		// candidates. It needs no tuning and does not care that cosine
		// similarity and BM25 live on unrelated scales.
		depth := 4 * q.limit
		if depth < 50 {
			depth = 50
		}
		byID := make(map[string]*scored)
		get := func(id string) *scored {
			sc := byID[id]
			if sc == nil {
				sc = &scored{id: id}
				byID[id] = sc
			}
			return sc
		}
		if s.vecs != nil {
			for rank, h := range s.vecs.Search(q.qv, depth, allow) {
				sc := get(h.ID)
				sc.score += 1 / float64(rrfK+rank+1)
				sc.vector = f64(float64(h.Score))
			}
		}
		for rank, h := range s.text.Search(q.query, depth, allow) {
			sc := get(h.ID)
			sc.score += 1 / float64(rrfK+rank+1)
			sc.text = f64(h.Score)
		}
		best := 2 / float64(rrfK+1) // first in both lists
		for _, sc := range byID {
			sc.score /= best
			if sc.vector == nil && s.vecs != nil {
				// Found by keywords only. Report its similarity anyway, so
				// that vector_score means the same thing on every hit.
				if v, ok := s.vecs.Get(sc.id); ok {
					sc.vector = f64(float64(vector.Dot(q.qv, v)))
				}
			}
			ranked = append(ranked, *sc)
		}
		sort.Slice(ranked, func(i, j int) bool {
			if ranked[i].score != ranked[j].score {
				return ranked[i].score > ranked[j].score
			}
			return ranked[i].id < ranked[j].id
		})
	}

	// A similarity floor only means something when the query has a vector.
	floor := q.minSim != nil && (q.mode == ModeHybrid || q.mode == ModeVector)
	out := make([]MemoryHit, 0, q.limit)
	for _, sc := range ranked {
		if floor && (sc.vector == nil || *sc.vector < *q.minSim) {
			continue
		}
		if len(out) == q.limit {
			break
		}
		out = append(out, MemoryHit{
			Memory:      s.memoryOut(s.mems[sc.id], q.includeEmbedding),
			Score:       sc.score,
			VectorScore: sc.vector,
			TextScore:   sc.text,
		})
	}
	return out
}

// ReembedResult reports what a re-embedding did.
type ReembedResult struct {
	Embedder   string `json:"embedder" desc:"Embedder the namespace's vectors now come from."`
	Dimensions int    `json:"dimensions" desc:"Size of the namespace's vectors."`
	Reembedded int    `json:"reembedded" desc:"Number of memories that were given a new vector."`
}

// reembedChunk is how many memories are embedded and committed at a time.
const reembedChunk = 64

// reembedPatientPasses is how many times Reembed goes over the namespace
// without stopping writers before it finishes the remainder with writers held
// off.
const reembedPatientPasses = 3

// Reembed rebuilds the namespace's vectors with the server's current
// embedder. Use it after changing embedders, or after enabling one on a
// namespace that was written without. It can run while the namespace is in
// use: until it finishes, memories that have not been reached yet are found
// by keyword search only. When it returns without an error, every memory has
// a vector.
func (n *Namespace) Reembed(ctx context.Context) (*ReembedResult, error) {
	e := n.e
	emb := e.opts.Embedder
	if emb == nil {
		return nil, Errorf(CodeFailedPrecondition, "no embedder is configured on this server, so there is nothing to embed with")
	}
	ns, err := e.open(n.name, false)
	if err != nil {
		return nil, err
	}
	if ns == nil {
		return nil, Errorf(CodeNotFound, "namespace %q does not exist", n.name)
	}

	// Learn the vector size. Some embedders only know it after a first call.
	probe, err := e.embed(ctx, []string{"dimension probe"})
	if err != nil {
		return nil, err
	}
	dims := len(probe[0])
	res := &ReembedResult{Embedder: emb.ID(), Dimensions: dims}

	// Step one: point the namespace at the new vector space. Applying this
	// record empties the vector index, and from here on ordinary writes
	// embed with the current embedder.
	ns.wmu.Lock()
	if ns.st.embedder != emb.ID() || ns.st.dims != dims {
		b, err := ns.begin(ctx)
		if err == nil {
			if err = b.add(OpNamespaceMeta, metaImage{Embedder: emb.ID(), Dims: dims}); err == nil {
				err = b.commit()
			}
		}
		if err != nil {
			ns.wmu.Unlock()
			return nil, err
		}
	}
	ns.wmu.Unlock()

	// Step two: give every memory that has no vector one. A pass embeds
	// without holding the write lock, so a slow embedder never stalls
	// writers. The price is that a memory changed during a pass has to be
	// left for the next one: if its text changed, its own write embedded it,
	// but if only its labels changed it still has no vector. After a few
	// passes the remainder is done with writers held off, so the operation
	// finishes with nothing left out however busy the namespace is.
	for pass := 1; ; pass++ {
		written, left, err := e.reembedPass(ctx, ns, pass > reembedPatientPasses)
		res.Reembedded += written
		if ferr := ns.flushed(); err == nil {
			err = ferr
		}
		if err != nil {
			return res, err
		}
		if left == 0 {
			return res, nil
		}
	}
}

// reembedPass embeds the memories that have no vector. It reports how many
// it gave one, and how many it had to leave because they changed while their
// text was with the embedder. With exclusive set it holds the write lock from
// start to end, so nothing can change and nothing is left.
func (e *Engine) reembedPass(ctx context.Context, ns *namespace, exclusive bool) (written, left int, err error) {
	if exclusive {
		ns.wmu.Lock()
		defer ns.wmu.Unlock()
	}
	type item struct {
		id   string
		seq  uint64
		text string
	}
	var pending []item
	ns.mu.RLock()
	for id, m := range ns.st.mems {
		if ns.st.vecs == nil || !ns.st.vecs.Has(id) {
			pending = append(pending, item{id, m.Seq, m.Content})
		}
	}
	ns.mu.RUnlock()
	sort.Slice(pending, func(i, j int) bool { return pending[i].id < pending[j].id })

	for start := 0; start < len(pending); start += reembedChunk {
		chunk := pending[start:min(start+reembedChunk, len(pending))]
		texts := make([]string, len(chunk))
		for i := range chunk {
			texts[i] = chunk[i].text
		}
		vecs, err := e.embed(ctx, texts)
		if err != nil {
			return written, left, err
		}
		// store writes the vectors of the memories that are still as they
		// were when their text was read.
		store := func() (stored, skipped int, err error) {
			b, err := ns.begin(ctx)
			if err != nil {
				return 0, 0, err
			}
			for i, it := range chunk {
				m := ns.st.mems[it.id]
				if m == nil {
					continue // deleted meanwhile
				}
				if m.Seq != it.seq {
					skipped++
					continue
				}
				if err := b.stageVector(vecs[i], true); err != nil {
					return 0, 0, err
				}
				next := *m
				next.Seq = b.nextSeq()
				if err := b.add(OpMemoryPut, memoryImage{Memory: next, Vec: encodeVector(vecs[i])}); err != nil {
					return 0, 0, err
				}
				stored++
			}
			return stored, skipped, b.commit()
		}
		if !exclusive {
			ns.wmu.Lock()
		}
		stored, skipped, err := store()
		if !exclusive {
			ns.wmu.Unlock()
		}
		if err != nil {
			return written, left, err
		}
		written += stored
		left += skipped
	}
	return written, left, nil
}
