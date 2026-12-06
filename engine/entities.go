package engine

import (
	"context"
	"slices"
	"sort"
	"strings"

	"github.com/ravistakumar/holdfast/internal/ulid"
)

// EntityResolve asks for the entity a name refers to.
type EntityResolve struct {
	Type          string         `json:"type" desc:"Entity type, for example person, org, project, repo or file. Lowercased."`
	Name          string         `json:"name" desc:"The name as you encountered it. Matching ignores case and punctuation."`
	Aliases       []string       `json:"aliases,omitempty" desc:"Other names for the entity. Used only if the entity is created by this call."`
	Attributes    map[string]any `json:"attributes,omitempty" desc:"Arbitrary JSON object describing the entity. Used only if the entity is created by this call."`
	Create        *bool          `json:"create,omitempty" desc:"Create the entity when nothing matches. Set false to look up without creating." default:"true"`
	MinSimilarity *float64       `json:"min_similarity,omitempty" desc:"Accept the closest existing entity of this type as a match when its name similarity is at least this value (0 to 1; 0.8 is a reasonable choice). Off by default: only exact name and alias matches count." min:"0" max:"1"`
}

// EntityResolution is the answer to an EntityResolve.
type EntityResolution struct {
	Entity     *Entity           `json:"entity,omitempty" desc:"The matching or newly created entity. Absent when nothing matched and create was false."`
	Created    bool              `json:"created" desc:"True if this call created the entity."`
	MatchedBy  string            `json:"matched_by,omitempty" desc:"How an existing entity was matched: name, alias or similar."`
	Candidates []EntityCandidate `json:"candidates,omitempty" desc:"Existing entities of the same type with similar names, best first. If one of them is the same real-world thing, merge with entity_merge."`
}

// EntityPatch describes changes to an entity. Nil fields are left as they are.
type EntityPatch struct {
	ID              string         `json:"id" desc:"ID of the entity to change."`
	Name            *string        `json:"name,omitempty" desc:"New canonical name. The old name stops resolving unless you also add it as an alias."`
	Aliases         *[]string      `json:"aliases,omitempty" desc:"New alias list. Replaces the old list."`
	AddAliases      []string       `json:"add_aliases,omitempty" desc:"Aliases to add to the existing list."`
	Attributes      map[string]any `json:"attributes,omitempty" desc:"New attributes. Replaces the old object unless merge_attributes is true."`
	MergeAttributes bool           `json:"merge_attributes,omitempty" desc:"Merge attributes into the existing object (JSON merge patch: null removes a key) instead of replacing it."`
}

// EntityQuery lists entities.
type EntityQuery struct {
	Type   string `json:"type,omitempty" desc:"Only entities of this type."`
	Query  string `json:"query,omitempty" desc:"Only entities with a name or alias containing this text. Matching ignores case and punctuation."`
	Limit  int    `json:"limit,omitempty" desc:"Maximum number of entities to return." default:"50" min:"1" max:"1000"`
	Cursor string `json:"cursor,omitempty" desc:"Pass next_cursor from the previous response to get the next page."`
}

// EntityPage is one page of entities, ordered by type and name.
type EntityPage struct {
	Entities   []Entity `json:"entities"`
	NextCursor string   `json:"next_cursor,omitempty" desc:"Present when there are more results."`
}

// EntityMergeResult reports what a merge did.
type EntityMergeResult struct {
	Entity   Entity `json:"entity" desc:"The surviving entity, which now carries the merged entity's names and attributes."`
	Merged   string `json:"merged" desc:"ID of the entity that was folded in. It keeps resolving to the survivor."`
	Memories int    `json:"memories" desc:"Number of memories that were linked to the merged entity and now point at the survivor."`
	Events   int    `json:"events" desc:"Number of events that involved the merged entity and now point at the survivor."`
}

const (
	// candidateFloor is the name similarity below which an entity is not
	// worth showing as a possible duplicate.
	candidateFloor = 0.4
	maxCandidates  = 5
)

func normType(t string) string { return strings.ToLower(strings.TrimSpace(t)) }

func checkEntityName(typ, name string) error {
	if !entityTypeRE.MatchString(typ) {
		return Errorf(CodeInvalidArgument,
			"entity type %q is not valid: use 1-64 characters from a-z, 0-9, '.', '_' and '-', starting with a letter or digit", typ)
	}
	if err := checkText("entity name", name, maxLabelBytes, true); err != nil {
		return err
	}
	if normalizeName(name) == "" {
		return Errorf(CodeInvalidArgument, "entity name is empty")
	}
	return nil
}

// cleanAliases validates aliases and drops ones that add nothing: repeats,
// and spellings that already normalize to the entity's own name.
func cleanAliases(name string, aliases []string) ([]string, error) {
	seen := map[string]struct{}{normalizeName(name): {}}
	var out []string
	for _, a := range aliases {
		a = strings.TrimSpace(a)
		if err := checkText("alias", a, maxLabelBytes, true); err != nil {
			return nil, err
		}
		key := normalizeName(a)
		if key == "" {
			return nil, Errorf(CodeInvalidArgument, "alias is empty")
		}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, a)
	}
	return out, nil
}

// checkAliasCount enforces the limit on the aliases of one entity.
func (e *Engine) checkAliasCount(n int) error {
	if n > e.limits.MaxAliases {
		return Errorf(CodeInvalidArgument, "the entity would have %d aliases; the limit is %d", n, e.limits.MaxAliases)
	}
	return nil
}

// lookupRef finds the entity a reference points at, following merges.
func (s *state) lookupRef(ref *EntityRef) (string, bool) {
	if ref.ID != "" {
		id := s.canon(ref.ID)
		_, ok := s.ents[id]
		return id, ok
	}
	id, ok := s.names[nameKey(normType(ref.Type), normalizeName(ref.Name))]
	return id, ok
}

// resolveRefs turns entity references into IDs. A reference by name to an
// entity that does not exist stages the record that creates it, so linking a
// memory to "the Atlas project" needs no separate call.
func (b *batch) resolveRefs(refs []EntityRef) ([]string, error) {
	if len(refs) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(refs))
	seen := make(map[string]struct{}, len(refs))
	for i := range refs {
		ref := &refs[i]
		var id string
		if ref.ID != "" {
			found, ok := b.st.lookupRef(ref)
			if !ok {
				return nil, Errorf(CodeNotFound, "entity %q does not exist", ref.ID)
			}
			id = found
		} else {
			key := nameKey(ref.Type, normalizeName(ref.Name))
			if found, ok := b.st.names[key]; ok {
				id = found
			} else if staged := b.newEnts[key]; staged != nil {
				id = staged.ID
			} else {
				ent := &Entity{
					ID: ulid.New("ent", b.ts), Type: ref.Type, Name: strings.TrimSpace(ref.Name),
					CreatedAt: b.ts, UpdatedAt: b.ts, Seq: b.nextSeq(),
				}
				if err := b.add(OpEntityPut, ent); err != nil {
					return nil, err
				}
				if b.newEnts == nil {
					b.newEnts = make(map[string]*Entity)
				}
				b.newEnts[key] = ent
				id = ent.ID
			}
		}
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out, nil
}

// nameConflict reports whether any of the entity's names already belongs to
// a different entity.
func (s *state) nameConflict(e *Entity) error {
	for _, k := range entityKeys(e) {
		if owner, ok := s.names[k]; ok && owner != e.ID {
			other := s.ents[owner]
			return Errorf(CodeAlreadyExists,
				"the name %q already resolves to %s %q (%s). Use that entity, or merge the two with entity_merge.",
				k[strings.IndexByte(k, 0)+1:], other.Type, other.Name, owner).With("entity_id", owner)
		}
	}
	return nil
}

// trigrams returns the distinct three-character substrings of a normalized
// name, padded so that the start and end of the name count too. Each is
// packed into one integer (a code point needs 21 bits) and the result is in
// ascending order. It reuses buf, so comparing many names costs no
// allocation.
func trigrams(buf []uint64, normalized string) []uint64 {
	buf = buf[:0]
	before, last := rune(-1), ' '
	add := func(r rune) {
		if before >= 0 {
			buf = append(buf, uint64(before)<<42|uint64(last)<<21|uint64(r))
		}
		before, last = last, r
	}
	for _, r := range normalized {
		add(r)
	}
	add(' ')
	slices.Sort(buf)
	return slices.Compact(buf)
}

// similarity is the Dice coefficient of two trigram sets, each as returned by
// trigrams: 1 for identical names, 0 for names with nothing in common. It
// tolerates typos, missing suffixes ("Acme" vs "Acme Inc") and reordered
// words.
func similarity(a, b []uint64) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	shared := 0
	for i, j := 0, 0; i < len(a) && j < len(b); {
		switch {
		case a[i] < b[j]:
			i++
		case a[i] > b[j]:
			j++
		default:
			shared++
			i++
			j++
		}
	}
	return 2 * float64(shared) / float64(len(a)+len(b))
}

// candidates returns the entities of a type whose names resemble name, best
// first. An entity scores by its closest name or alias.
//
// This compares the name with every name of that type: there is no index for
// similarity yet, so the cost grows with the number of entities.
func (s *state) candidates(typ, name string) []EntityCandidate {
	want := trigrams(nil, normalizeName(name))
	best := make(map[string]float64)
	prefix := typ + "\x00"
	var buf []uint64
	for key, id := range s.names {
		if !strings.HasPrefix(key, prefix) {
			continue
		}
		buf = trigrams(buf, key[len(prefix):])
		if score := similarity(want, buf); score >= candidateFloor && score > best[id] {
			best[id] = score
		}
	}
	out := make([]EntityCandidate, 0, len(best))
	for id, score := range best {
		out = append(out, EntityCandidate{Entity: *s.ents[id], Score: score})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Entity.ID < out[j].Entity.ID
	})
	if len(out) > maxCandidates {
		out = out[:maxCandidates]
	}
	return out
}

// ResolveEntity returns the entity a name refers to, creating it if there is
// none. Resolution is deterministic: a name matches an entity of the same
// type when it equals the entity's name or one of its aliases, ignoring case
// and punctuation. Fuzzy matches are only ever reported as candidates, unless
// the caller opts in with MinSimilarity.
func (n *Namespace) ResolveEntity(ctx context.Context, in EntityResolve) (*EntityResolution, error) {
	e := n.e
	in.Type = normType(in.Type)
	in.Name = strings.TrimSpace(in.Name)
	if err := checkEntityName(in.Type, in.Name); err != nil {
		return nil, err
	}
	aliases, err := cleanAliases(in.Name, in.Aliases)
	if err == nil {
		err = e.checkAliasCount(len(aliases))
	}
	if err != nil {
		return nil, err
	}
	if err := checkObject("attributes", in.Attributes, e.limits.MaxMetadataBytes); err != nil {
		return nil, err
	}
	if in.MinSimilarity != nil && (*in.MinSimilarity < 0 || *in.MinSimilarity > 1) {
		return nil, Errorf(CodeInvalidArgument, "min_similarity must be between 0 and 1")
	}
	create := in.Create == nil || *in.Create

	// look answers from what exists, if it can. It returns nil when the
	// entity has to be created, along with the similar entities it found and
	// the revision of the name index it looked at.
	look := func(st *state) (*EntityResolution, []EntityCandidate, uint64) {
		if id, ok := st.names[nameKey(in.Type, normalizeName(in.Name))]; ok {
			ent := *st.ents[id]
			by := "alias"
			if normalizeName(ent.Name) == normalizeName(in.Name) {
				by = "name"
			}
			return &EntityResolution{Entity: &ent, MatchedBy: by}, nil, st.namesRev
		}
		cands := st.candidates(in.Type, in.Name)
		if in.MinSimilarity != nil && len(cands) > 0 && cands[0].Score >= *in.MinSimilarity {
			ent := cands[0].Entity
			return &EntityResolution{Entity: &ent, MatchedBy: "similar", Candidates: cands}, cands, st.namesRev
		}
		if !create {
			return &EntityResolution{Candidates: cands}, cands, st.namesRev
		}
		return nil, cands, st.namesRev
	}

	// Looking up must not create the namespace, so try a read first.
	ns, err := e.open(n.name, create)
	if err != nil {
		return nil, err
	}
	if ns == nil {
		return &EntityResolution{}, nil
	}
	found, cands, rev := func() (*EntityResolution, []EntityCandidate, uint64) {
		ns.mu.RLock()
		defer ns.mu.RUnlock() // even if look panics: the server recovers, writers must not hang
		return look(ns.st)
	}()
	if found != nil {
		return found, nil
	}

	w := ns.lockWrites()
	defer w.unlock()
	b, err := ns.begin(ctx)
	if err != nil {
		return nil, err
	}
	if b.st.namesRev != rev {
		// Entities changed between the look above and taking the write lock:
		// someone may have created this one. Otherwise that look still
		// holds, and the names are not compared a second time while writers
		// wait.
		if found, cands, _ = look(b.st); found != nil {
			return found, nil
		}
	}
	ent := &Entity{
		ID: ulid.New("ent", b.ts), Type: in.Type, Name: in.Name, Aliases: aliases,
		Attributes: in.Attributes, CreatedAt: b.ts, UpdatedAt: b.ts, Seq: b.nextSeq(),
	}
	if err := b.st.nameConflict(ent); err != nil {
		return nil, err
	}
	if err := b.add(OpEntityPut, ent); err != nil {
		return nil, err
	}
	if err := b.commit(); err != nil {
		return nil, err
	}
	created := *ns.st.ents[ent.ID]
	if err := w.durable(); err != nil {
		return nil, err
	}
	return &EntityResolution{Entity: &created, Created: true, Candidates: cands}, nil
}

// UpdateEntity changes an entity's name, aliases or attributes.
func (n *Namespace) UpdateEntity(ctx context.Context, p EntityPatch) (*Entity, error) {
	e := n.e
	if err := checkID("id", p.ID); err != nil {
		return nil, err
	}
	notFound := Errorf(CodeNotFound, "entity %q does not exist", p.ID)
	ns, err := e.open(n.name, false)
	if err != nil {
		return nil, err
	}
	if ns == nil {
		return nil, notFound
	}
	w := ns.lockWrites()
	defer w.unlock()
	b, err := ns.begin(ctx)
	if err != nil {
		return nil, err
	}
	old := b.st.ents[b.st.canon(p.ID)]
	if old == nil {
		return nil, notFound
	}
	next := *old
	next.UpdatedAt = b.ts
	if p.Name != nil {
		next.Name = strings.TrimSpace(*p.Name)
		if err := checkEntityName(next.Type, next.Name); err != nil {
			return nil, err
		}
	}
	aliases := old.Aliases
	if p.Aliases != nil {
		aliases = *p.Aliases
	}
	aliases = append(append([]string(nil), aliases...), p.AddAliases...)
	if next.Aliases, err = cleanAliases(next.Name, aliases); err != nil {
		return nil, err
	}
	// The limit applies to what the caller asks for. An entity that is over
	// it already, because the limit was lowered, can still be changed in
	// other ways.
	if p.Aliases != nil || len(p.AddAliases) > 0 {
		if err := e.checkAliasCount(len(next.Aliases)); err != nil {
			return nil, err
		}
	}
	if p.Attributes != nil {
		if p.MergeAttributes {
			next.Attributes = mergePatch(old.Attributes, p.Attributes)
		} else {
			next.Attributes = p.Attributes
		}
		if err := checkObject("attributes", next.Attributes, e.limits.MaxMetadataBytes); err != nil {
			return nil, err
		}
	}
	if err := b.st.nameConflict(&next); err != nil {
		return nil, err
	}
	next.Seq = b.nextSeq()
	if err := b.add(OpEntityPut, &next); err != nil {
		return nil, err
	}
	if err := b.commit(); err != nil {
		return nil, err
	}
	out := *ns.st.ents[next.ID]
	if err := w.durable(); err != nil {
		return nil, err
	}
	return &out, nil
}

// MergeEntities folds one entity into another when both turn out to be the
// same thing. The survivor takes on the merged entity's names as aliases and
// its attributes (the survivor's own values win where both have a key). Every
// memory and event that pointed at the merged entity now points at the
// survivor, and the merged entity's ID keeps resolving to it.
func (n *Namespace) MergeEntities(ctx context.Context, fromID, intoID string) (*EntityMergeResult, error) {
	if err := checkID("from", fromID); err != nil {
		return nil, err
	}
	if err := checkID("into", intoID); err != nil {
		return nil, err
	}
	ns, err := n.e.open(n.name, false)
	if err != nil {
		return nil, err
	}
	if ns == nil {
		return nil, Errorf(CodeNotFound, "entity %q does not exist", fromID)
	}
	w := ns.lockWrites()
	defer w.unlock()
	b, err := ns.begin(ctx)
	if err != nil {
		return nil, err
	}
	st := b.st
	from, into := st.ents[st.canon(fromID)], st.ents[st.canon(intoID)]
	switch {
	case from == nil:
		return nil, Errorf(CodeNotFound, "entity %q does not exist", fromID)
	case into == nil:
		return nil, Errorf(CodeNotFound, "entity %q does not exist", intoID)
	case from.ID == into.ID:
		return nil, Errorf(CodeInvalidArgument, "%q and %q are already the same entity", fromID, intoID)
	case from.Type != into.Type:
		return nil, Errorf(CodeInvalidArgument, "cannot merge a %s into a %s: entities must have the same type", from.Type, into.Type)
	}

	next := *into
	next.UpdatedAt = b.ts
	aliases := append(append([]string(nil), into.Aliases...), from.Name)
	aliases = append(aliases, from.Aliases...)
	seen := map[string]struct{}{normalizeName(into.Name): {}}
	next.Aliases = nil
	for _, a := range aliases {
		if key := normalizeName(a); key != "" {
			if _, dup := seen[key]; !dup {
				seen[key] = struct{}{}
				next.Aliases = append(next.Aliases, a)
			}
		}
	}
	// The merged entity has to obey the same limits as any other, or later
	// changes to it would fail for a reason their caller did not cause.
	limits := n.e.limits
	if len(next.Aliases) > limits.MaxAliases {
		return nil, Errorf(CodeInvalidArgument,
			"merging would leave %s %q with %d aliases; the limit is %d. "+
				"Drop aliases that are not needed from either entity with entity_update, then merge again.",
			into.Type, into.Name, len(next.Aliases), limits.MaxAliases)
	}
	if len(from.Attributes) > 0 {
		merged := make(map[string]any, len(from.Attributes)+len(into.Attributes))
		for k, v := range from.Attributes {
			merged[k] = v
		}
		for k, v := range into.Attributes {
			merged[k] = v
		}
		if err := checkObject("attributes", merged, limits.MaxMetadataBytes); err != nil {
			return nil, Errorf(CodeOf(err),
				"the attributes of both entities do not fit in one: %s. "+
					"Drop attributes that are not needed from either entity with entity_update, then merge again.",
				AsError(err).Message)
		}
		next.Attributes = merged
	}
	next.MergedFrom = append(append(append([]string(nil), into.MergedFrom...), from.ID), from.MergedFrom...)

	res := &EntityMergeResult{Merged: from.ID, Memories: len(st.memsByEnt[from.ID])}
	for _, ev := range st.events {
		if st.eventHasEntity(ev, from.ID) {
			res.Events++
		}
	}
	next.Seq = b.nextSeq()
	if err := b.add(OpEntityMerge, mergeImage{From: from.ID, Into: next}); err != nil {
		return nil, err
	}
	if err := b.commit(); err != nil {
		return nil, err
	}
	res.Entity = *ns.st.ents[next.ID]
	if err := w.durable(); err != nil {
		return nil, err
	}
	return res, nil
}

// GetEntity returns the entity a reference points at. An ID that was merged
// away returns the surviving entity.
func (r *Reader) GetEntity(ref EntityRef) (*Entity, error) {
	if err := r.e.checkRef(&ref); err != nil {
		return nil, err
	}
	var out *Entity
	err := r.view(func(st *state) {
		if id, ok := st.lookupRef(&ref); ok {
			c := *st.ents[id]
			out = &c
		}
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		if ref.ID != "" {
			return nil, Errorf(CodeNotFound, "entity %q does not exist", ref.ID)
		}
		return nil, Errorf(CodeNotFound, "no %s named %q exists; entity_resolve can create it", ref.Type, ref.Name)
	}
	return out, nil
}

// ListEntities returns entities ordered by type and name.
func (r *Reader) ListEntities(q EntityQuery) (*EntityPage, error) {
	limit := clampLimit(q.Limit, 50, 1000)
	typ := normType(q.Type)
	needle := ""
	if q.Query != "" {
		needle = normalizeName(q.Query)
	}
	var after []string
	if q.Cursor != "" {
		var err error
		if after, err = decodeCursor(q.Cursor, 3); err != nil {
			return nil, err
		}
	}
	// Entities are listed by type, then name, with the ID as tiebreak.
	type keyed struct {
		key [3]string
		ent *Entity
	}
	less := func(a, b *[3]string) bool {
		for i := range a {
			if a[i] != b[i] {
				return a[i] < b[i]
			}
		}
		return false
	}
	var cursor *[3]string
	if after != nil {
		cursor = &[3]string{after[0], after[1], after[2]}
	}
	// Pick under the lock, order afterwards: stored entities are never
	// changed in place, so the pointers stay good.
	var picked []keyed
	err := r.view(func(st *state) {
		for _, ent := range st.ents {
			if typ != "" && ent.Type != typ {
				continue
			}
			k := keyed{[3]string{ent.Type, normalizeName(ent.Name), ent.ID}, ent}
			if cursor != nil && !less(cursor, &k.key) {
				continue
			}
			if needle != "" {
				hit := strings.Contains(k.key[1], needle)
				for i := 0; !hit && i < len(ent.Aliases); i++ {
					hit = strings.Contains(normalizeName(ent.Aliases[i]), needle)
				}
				if !hit {
					continue
				}
			}
			picked = append(picked, k)
		}
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(picked, func(i, j int) bool { return less(&picked[i].key, &picked[j].key) })
	page := &EntityPage{Entities: make([]Entity, 0, min(len(picked), limit))}
	if len(picked) > limit {
		picked = picked[:limit]
		k := picked[limit-1].key
		page.NextCursor = encodeCursor(k[0], k[1], k[2])
	}
	for _, k := range picked {
		page.Entities = append(page.Entities, *k.ent)
	}
	return page, nil
}
