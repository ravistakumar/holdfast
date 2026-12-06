package engine

import (
	"context"
	"encoding/json"
	"sort"
	"strings"

	"github.com/ravistakumar/holdfast/internal/filter"
)

// StatePut describes a write to a state document.
type StatePut struct {
	Collection string          `json:"collection,omitempty" desc:"Collection to write to. Collections group related documents, for example tasks or settings." default:"default"`
	Key        string          `json:"key" desc:"Key of the document within the collection."`
	Value      json.RawMessage `json:"value" desc:"The JSON value to store. Any JSON type; objects are the most useful."`
	IfVersion  *uint64         `json:"if_version,omitempty" desc:"Compare-and-swap: write only if the document is currently at this version. Use 0 to write only if the document does not exist. On a mismatch the call fails with version_conflict and changes nothing."`
	Merge      bool            `json:"merge,omitempty" desc:"Merge value into the existing object (JSON merge patch: null removes a key) instead of replacing the whole document."`
}

// StateQuery lists the documents of a collection.
type StateQuery struct {
	Collection string         `json:"collection,omitempty" desc:"Collection to list." default:"default"`
	Prefix     string         `json:"prefix,omitempty" desc:"Only documents whose key starts with this."`
	Filter     map[string]any `json:"filter,omitempty" desc:"Only documents whose value is an object matching this, for example {\"status\": \"open\"}. Operators: $eq $ne $gt $gte $lt $lte $in $nin $exists $and $or $not."`
	Limit      int            `json:"limit,omitempty" desc:"Maximum number of documents to return." default:"50" min:"1" max:"1000"`
	Cursor     string         `json:"cursor,omitempty" desc:"Pass next_cursor from the previous response to get the next page."`
}

// StatePage is one page of state documents, ordered by key.
type StatePage struct {
	Documents  []StateDoc `json:"documents"`
	NextCursor string     `json:"next_cursor,omitempty" desc:"Present when there are more results."`
}

func checkStateKey(key string) error {
	return checkText("key", key, maxKeyBytes, true)
}

// versionConflict describes a failed compare-and-swap in terms the caller can
// act on.
func versionConflict(collection, key string, want, have uint64) *Error {
	var e *Error
	switch {
	case have == 0:
		e = Errorf(CodeVersionConflict, "state %s/%s does not exist, but version %d was expected", collection, key, want)
	case want == 0:
		e = Errorf(CodeVersionConflict, "state %s/%s already exists (version %d)", collection, key, have)
	default:
		e = Errorf(CodeVersionConflict, "state %s/%s is at version %d, not %d: it changed since you read it. Read it again and retry.",
			collection, key, have, want)
	}
	return e.With("current_version", have)
}

// current returns the latest version of a key, which may be a tombstone, or
// nil if the key has never been written.
func (s *state) current(collection, key string) *StateDoc {
	if entry := s.docs[collection][key]; entry != nil {
		return entry.cur
	}
	return nil
}

// PutState writes a state document and returns its new version.
func (n *Namespace) PutState(ctx context.Context, in StatePut) (*StateDoc, error) {
	e := n.e
	coll, err := checkCollection(in.Collection)
	if err != nil {
		return nil, err
	}
	if err := checkStateKey(in.Key); err != nil {
		return nil, err
	}
	value, err := checkJSON("value", in.Value, e.limits.MaxValueBytes, true)
	if err != nil {
		return nil, err
	}
	ns, err := e.open(n.name, true)
	if err != nil {
		return nil, err
	}
	w := ns.lockWrites()
	defer w.unlock()
	b, err := ns.begin(ctx)
	if err != nil {
		return nil, err
	}
	cur := b.st.current(coll, in.Key)
	live := cur != nil && !cur.Deleted
	if in.IfVersion != nil {
		have := uint64(0)
		if live {
			have = cur.Version
		}
		if *in.IfVersion != have {
			return nil, versionConflict(coll, in.Key, *in.IfVersion, have)
		}
	}
	if in.Merge {
		base := json.RawMessage("{}")
		if live {
			base = cur.Value
		}
		if value, err = mergeJSON(base, value); err != nil {
			return nil, Errorf(CodeInvalidArgument, "value cannot be merged: %v", err)
		}
		if len(value) > e.limits.MaxValueBytes {
			return nil, Errorf(CodePayloadTooLarge, "merged value is %d bytes; the limit is %d", len(value), e.limits.MaxValueBytes)
		}
	}
	doc := StateDoc{Collection: coll, Key: in.Key, Value: value, Version: 1, CreatedAt: b.ts, UpdatedAt: b.ts, Seq: b.nextSeq()}
	if cur != nil {
		doc.Version = cur.Version + 1
		if live {
			doc.CreatedAt = cur.CreatedAt
		}
	}
	if err := b.add(OpStatePut, doc); err != nil {
		return nil, err
	}
	if err := b.commit(); err != nil {
		return nil, err
	}
	out := *ns.st.current(coll, in.Key)
	if err := w.durable(); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteState removes a state document and reports whether it existed.
// ifVersion, when non-nil, makes the delete conditional exactly as in
// PutState.
func (n *Namespace) DeleteState(ctx context.Context, collection, key string, ifVersion *uint64) (bool, error) {
	coll, err := checkCollection(collection)
	if err != nil {
		return false, err
	}
	if err := checkStateKey(key); err != nil {
		return false, err
	}
	ns, err := n.e.open(n.name, false)
	if err != nil {
		return false, err
	}
	if ns == nil {
		if ifVersion != nil && *ifVersion != 0 {
			return false, versionConflict(coll, key, *ifVersion, 0)
		}
		return false, nil
	}
	w := ns.lockWrites()
	defer w.unlock()
	b, err := ns.begin(ctx)
	if err != nil {
		return false, err
	}
	cur := b.st.current(coll, key)
	live := cur != nil && !cur.Deleted
	if ifVersion != nil {
		have := uint64(0)
		if live {
			have = cur.Version
		}
		if *ifVersion != have {
			return false, versionConflict(coll, key, *ifVersion, have)
		}
	}
	if !live {
		return false, nil
	}
	tomb := StateDoc{
		Collection: coll, Key: key, Value: json.RawMessage("null"), Version: cur.Version + 1,
		Deleted: true, CreatedAt: cur.CreatedAt, UpdatedAt: b.ts, Seq: b.nextSeq(),
	}
	if err := b.add(OpStateDelete, tomb); err != nil {
		return false, err
	}
	if err := b.commit(); err != nil {
		return false, err
	}
	return true, w.durable()
}

// GetState returns the current version of a state document.
func (r *Reader) GetState(collection, key string) (*StateDoc, error) {
	coll, err := checkCollection(collection)
	if err != nil {
		return nil, err
	}
	if err := checkStateKey(key); err != nil {
		return nil, err
	}
	var out *StateDoc
	err = r.view(func(st *state) {
		if cur := st.current(coll, key); cur != nil && !cur.Deleted {
			c := *cur
			out = &c
		}
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, Errorf(CodeNotFound, "state %s/%s does not exist", coll, key)
	}
	return out, nil
}

// listState returns live documents of a collection in key order, starting
// after the key `after`, up to limit, and whether more remain.
func (s *state) listState(coll, prefix, after string, f *filter.Filter, limit int) (docs []StateDoc, more bool) {
	entries := s.docs[coll]
	keys := make([]string, 0, len(entries))
	for key, entry := range entries {
		if entry.cur.Deleted || key <= after || !strings.HasPrefix(key, prefix) {
			continue
		}
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		cur := entries[key].cur
		if f != nil {
			// A filter can only match an object. Values are decoded on
			// demand; unfiltered listings never pay for it.
			var obj map[string]any
			if json.Unmarshal(cur.Value, &obj) != nil || !f.Match(obj) {
				continue
			}
		}
		if len(docs) == limit {
			return docs, true
		}
		docs = append(docs, *cur)
	}
	return docs, false
}

// ListState returns the documents of a collection, ordered by key.
func (r *Reader) ListState(q StateQuery) (*StatePage, error) {
	coll, err := checkCollection(q.Collection)
	if err != nil {
		return nil, err
	}
	f, err := filter.Parse(q.Filter)
	if err != nil {
		return nil, Errorf(CodeInvalidArgument, "filter is not valid: %v", err)
	}
	limit := clampLimit(q.Limit, 50, 1000)
	after := ""
	if q.Cursor != "" {
		parts, err := decodeCursor(q.Cursor, 1)
		if err != nil {
			return nil, err
		}
		after = parts[0]
	}
	page := &StatePage{}
	var more bool
	err = r.view(func(st *state) { page.Documents, more = st.listState(coll, q.Prefix, after, f, limit) })
	if err != nil {
		return nil, err
	}
	if page.Documents == nil {
		page.Documents = []StateDoc{}
	}
	if more {
		page.NextCursor = encodeCursor(page.Documents[len(page.Documents)-1].Key)
	}
	return page, nil
}

// StateHistory returns the most recent versions of a state document, newest
// first, including the tombstones left by deletes. Only the last few versions
// are kept at hand (see Options.StateHistory); older ones are still in the
// log and can be read with time travel.
func (r *Reader) StateHistory(collection, key string, limit int) ([]StateDoc, error) {
	coll, err := checkCollection(collection)
	if err != nil {
		return nil, err
	}
	if err := checkStateKey(key); err != nil {
		return nil, err
	}
	limit = clampLimit(limit, 20, 1000)
	var out []StateDoc
	err = r.view(func(st *state) {
		entry := st.docs[coll][key]
		if entry == nil {
			return
		}
		out = make([]StateDoc, 0, len(entry.history))
		for i := len(entry.history) - 1; i >= 0 && len(out) < limit; i-- {
			out = append(out, *entry.history[i])
		}
	})
	if err != nil {
		return nil, err
	}
	if out == nil {
		return nil, Errorf(CodeNotFound, "state %s/%s has never been written", coll, key)
	}
	return out, nil
}
