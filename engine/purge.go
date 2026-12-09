package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ravistakumar/holdfast/internal/jsonx"
	"github.com/ravistakumar/holdfast/internal/wal"
)

// A purge removes the values of named items from a namespace's history: the
// log records that carried them are replaced by stubs, the snapshots are
// rewritten, and the state forgets them. See docs/design/purge.md.

const (
	// purgeMarker is written before a purge's record is committed and removed
	// once the purge has finished. Finding it at open means a crash
	// interrupted a purge, which the open then finishes.
	purgeMarker = "purge-pending.json"

	maxPurgeTargets     = 1000
	maxPurgeReasonBytes = 200
)

// PurgeTarget names one item to purge. Set exactly one of memory_id, key
// (with collection), event_id and entity_id.
type PurgeTarget struct {
	MemoryID   string `json:"memory_id,omitempty" desc:"ID of a memory. It is deleted if it still exists."`
	Collection string `json:"collection,omitempty" desc:"Collection of a state document, together with key. Defaults to default."`
	Key        string `json:"key,omitempty" desc:"Key of a state document. It is deleted if it still exists."`
	EventID    string `json:"event_id,omitempty" desc:"ID of an event. It stays in the timeline as a stub with only its id, type and time."`
	EntityID   string `json:"entity_id,omitempty" desc:"ID of an entity. It stays as a stub with only its id and type, and no name resolves to it. Name every entity it was merged with too: the survivor and everything merged into it."`
}

// PurgeInput is the argument of Purge.
type PurgeInput struct {
	Targets []PurgeTarget `json:"targets" desc:"The items whose values to remove from the history, by ID or by collection and key (1 to 1000). Search first to find them; purge never matches by content."`
	Reason  string        `json:"reason" desc:"A short label kept in the log with the purge, for the audit trail, for example erasure-request-1234. Never the purged content."`
}

// PurgeResult reports what a purge did.
type PurgeResult struct {
	Seq                uint64 `json:"seq" desc:"Sequence number of the history.purge record."`
	RecordsRedacted    int    `json:"records_redacted" desc:"Log records whose values were replaced by stubs."`
	SegmentsRewritten  int    `json:"segments_rewritten" desc:"Log segment files rewritten."`
	SnapshotsRewritten int    `json:"snapshots_rewritten" desc:"Snapshot files rewritten without the values."`
	SnapshotsDeleted   int    `json:"snapshots_deleted" desc:"Snapshot files deleted because they could not be read, and so could not be rewritten."`
	TornFilesDeleted   int    `json:"torn_files_deleted" desc:"Files of incomplete writes, set aside by crash recovery, that were deleted because they may hold a value."`
}

// purgeImage is the image of a history.purge record.
type purgeImage struct {
	Targets []PurgeTarget `json:"targets"`
	Reason  string        `json:"reason"`
}

// checkTargets checks the targets of a purge record or request and returns
// them with defaults filled in and duplicates removed.
func checkTargets(targets []PurgeTarget) ([]PurgeTarget, error) {
	if len(targets) == 0 || len(targets) > maxPurgeTargets {
		return nil, Errorf(CodeInvalidArgument, "targets must name 1 to %d items; it names %d", maxPurgeTargets, len(targets))
	}
	seen := map[string]bool{}
	out := make([]PurgeTarget, 0, len(targets))
	for i, t := range targets {
		withDefault := t
		if withDefault.Key != "" && withDefault.Collection == "" {
			withDefault.Collection = DefaultCollection
		}
		if !withDefault.wellFormed() {
			return nil, Errorf(CodeInvalidArgument,
				"targets[%d] must set exactly one of memory_id, key (with collection), event_id or entity_id", i)
		}
		var err error
		switch {
		case t.MemoryID != "":
			err = checkID("memory_id", t.MemoryID)
		case t.EventID != "":
			err = checkID("event_id", t.EventID)
		case t.EntityID != "":
			err = checkID("entity_id", t.EntityID)
		default:
			if t.Collection, err = checkCollection(t.Collection); err == nil {
				err = checkStateKey(t.Key)
			}
		}
		if err != nil {
			return nil, err
		}
		if k := t.key(); !seen[k] {
			seen[k] = true
			out = append(out, t)
		}
	}
	return out, nil
}

// wellFormed reports whether the target names exactly one item.
func (t PurgeTarget) wellFormed() bool {
	set := 0
	for _, s := range []string{t.MemoryID, t.Key, t.EventID, t.EntityID} {
		if s != "" {
			set++
		}
	}
	return set == 1 && (t.Key != "") == (t.Collection != "")
}

// key identifies the target's item.
func (t PurgeTarget) key() string {
	switch {
	case t.MemoryID != "":
		return "memory " + t.MemoryID
	case t.EventID != "":
		return "event " + t.EventID
	case t.EntityID != "":
		return "entity " + t.EntityID
	}
	return "state " + t.Collection + "/" + t.Key
}

// purgeSet is the targets of a purge, by kind, for matching records and
// state against them.
type purgeSet struct {
	mems, events, ents map[string]bool
	docs               map[[2]string]bool
}

func newPurgeSet(targets []PurgeTarget) *purgeSet {
	p := &purgeSet{mems: map[string]bool{}, events: map[string]bool{}, ents: map[string]bool{}, docs: map[[2]string]bool{}}
	for _, t := range targets {
		switch {
		case t.MemoryID != "":
			p.mems[t.MemoryID] = true
		case t.EventID != "":
			p.events[t.EventID] = true
		case t.EntityID != "":
			p.ents[t.EntityID] = true
		default:
			p.docs[[2]string{t.Collection, t.Key}] = true
		}
	}
	return p
}

// The stubs that replace a purged item's images. Each keeps only what
// identity, ordering and versions depend on, and is its own stub.

func stubMemory(m *Memory) *Memory {
	return &Memory{ID: m.ID, CreatedAt: m.CreatedAt, UpdatedAt: m.UpdatedAt, Seq: m.Seq, Purged: true}
}

func stubDoc(d *StateDoc) *StateDoc {
	return &StateDoc{Collection: d.Collection, Key: d.Key, Value: json.RawMessage("null"), Version: d.Version, Deleted: d.Deleted,
		CreatedAt: d.CreatedAt, UpdatedAt: d.UpdatedAt, Seq: d.Seq, Purged: true}
}

func stubEvent(e *Event) *Event {
	return &Event{ID: e.ID, Type: e.Type, TS: e.TS, Seq: e.Seq, Purged: true}
}

func stubEntity(e *Entity) *Entity {
	return &Entity{ID: e.ID, Type: e.Type, MergedFrom: e.MergedFrom, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt, Seq: e.Seq, Purged: true}
}

// stub returns the image that replaces a decoded record image that carries a
// target's value, and the target it belongs to; nil if the image carries
// none.
func (p *purgeSet) stub(image any) (any, string) {
	switch img := image.(type) {
	case *memoryPut:
		if p.mems[img.mem.ID] {
			return &memoryImage{Memory: *stubMemory(img.mem)}, PurgeTarget{MemoryID: img.mem.ID}.key()
		}
	case *StateDoc:
		if p.docs[[2]string{img.Collection, img.Key}] {
			return stubDoc(img), PurgeTarget{Collection: img.Collection, Key: img.Key}.key()
		}
	case *Event:
		if p.events[img.ID] {
			return stubEvent(img), PurgeTarget{EventID: img.ID}.key()
		}
	case *Entity:
		if p.ents[img.ID] {
			return stubEntity(img), PurgeTarget{EntityID: img.ID}.key()
		}
	case *mergeImage:
		if p.ents[img.Into.ID] {
			return &mergeImage{From: img.From, Into: *stubEntity(&img.Into)}, PurgeTarget{EntityID: img.Into.ID}.key()
		}
	}
	return nil, ""
}

// redact replaces every image of a target that the state holds with its
// stub, with the same effect as having applied the stubbed records instead
// of the originals. Stubs are their own stubs, so it changes nothing that is
// already redacted.
func (s *state) redact(p *purgeSet) {
	// In a fixed order: what the indexes look like may depend on it (rule 2).
	for _, id := range sortedKeys(p.mems) {
		if m := s.mems[id]; m != nil {
			s.unlinkMemory(m)
			s.mems[id] = stubMemory(m)
			s.text.Upsert(id, "")
			if s.vecs != nil {
				s.vecs.Delete(id)
			}
		}
	}
	for _, ref := range sortedDocRefs(p.docs) {
		entry := s.docs[ref[0]][ref[1]]
		if entry == nil {
			continue
		}
		history := make([]*StateDoc, len(entry.history))
		for i, d := range entry.history {
			history[i] = stubDoc(d)
		}
		s.docs[ref[0]][ref[1]] = &docEntry{cur: history[len(history)-1], history: history}
	}
	for _, id := range sortedKeys(p.events) {
		e := s.eventByID[id]
		if e == nil {
			continue
		}
		stub := stubEvent(e)
		s.eventByID[id] = stub
		for i, x := range s.events {
			if x == e {
				s.events[i] = stub
				break
			}
		}
	}
	for _, id := range sortedKeys(p.ents) {
		if e := s.ents[id]; e != nil {
			s.dropEntityKeys(e)
			s.ents[id] = stubEntity(e)
		}
	}
}

func sortedDocRefs(m map[[2]string]bool) [][2]string {
	out := make([][2]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i][0] != out[j][0] {
			return out[i][0] < out[j][0]
		}
		return out[i][1] < out[j][1]
	})
	return out
}

// applyPurge applies a history.purge record.
func (s *state) applyPurge(img *purgeImage) {
	s.redact(newPurgeSet(img.Targets))
	s.namesRev++
	s.purges++
}

// holds reports whether the state holds anything of the target: the item
// itself, or for an entity, a redirect from it.
func (s *state) holds(t PurgeTarget) bool {
	switch {
	case t.MemoryID != "":
		return s.mems[t.MemoryID] != nil
	case t.EventID != "":
		return s.eventByID[t.EventID] != nil
	case t.EntityID != "":
		_, merged := s.redirects[t.EntityID]
		return s.ents[t.EntityID] != nil || merged
	}
	return s.docs[t.Collection][t.Key] != nil
}

// mergedWith returns, sorted, the entities that are not in the set but were
// merged with one that is: its survivor, and every other entity merged into
// that survivor. Merges cannot be undone and redirects always point at the
// last survivor, so the state at the head knows the whole family of every
// entity, even when compaction has dropped the merges themselves.
func (s *state) mergedWith(p *purgeSet) []string {
	if len(p.ents) == 0 || len(s.redirects) == 0 {
		return nil
	}
	roots := map[string]bool{}
	for id := range p.ents {
		roots[s.canon(id)] = true
	}
	need := map[string]bool{}
	for root := range roots {
		need[root] = true
	}
	for from, into := range s.redirects {
		if roots[into] {
			need[from] = true
		}
	}
	out := make([]string, 0, len(need))
	for id := range need {
		if !p.ents[id] {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func plural(n int, one, many string) string {
	if n == 1 {
		return fmt.Sprintf("%d %s", n, one)
	}
	return fmt.Sprintf("%d %s", n, many)
}

// Purge removes the values of the targets from the namespace's history. A
// memory or state document that still exists is deleted first; events and
// entities stay as stubs. Every log record that carried one of their values
// is replaced by a stub, every snapshot is rewritten, and files of incomplete
// writes are deleted. Readers of any point in time see the targets as
// purged. Writes wait while it runs.
func (n *Namespace) Purge(ctx context.Context, in PurgeInput) (*PurgeResult, error) {
	targets, err := checkTargets(in.Targets)
	if err != nil {
		return nil, err
	}
	if err := checkText("reason", in.Reason, maxPurgeReasonBytes, true); err != nil {
		return nil, err
	}
	ns, err := n.e.open(n.name, false)
	if err != nil {
		return nil, err
	}
	if ns == nil {
		return nil, Errorf(CodeNotFound, "namespace %q has never been written to, so there is nothing to purge", n.name)
	}
	ns.smu.Lock()
	defer ns.smu.Unlock()
	if ns.gone.Load() {
		return nil, Errorf(CodeUnavailable, "namespace %q was closed or deleted", n.name)
	}
	// A purge that failed part way in this process is finished first, so that
	// its marker is not overwritten.
	if err := ns.finishPendingPurge(); err != nil {
		return nil, err
	}

	set := newPurgeSet(targets)
	w := ns.lockWrites()
	defer w.unlock()
	if ns.broken != nil {
		return nil, ns.broken
	}
	head := ns.st.seq
	first := ns.log.First()
	reps, found, err := ns.stubsIn(first, head, set)
	if err != nil {
		return nil, ns.purgeFailed(err)
	}
	var missing []PurgeTarget
	for _, t := range targets {
		if !found[t.key()] && !ns.st.holds(t) {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		// Compaction may have left a target only in a snapshot.
		missing = ns.notInSnapshots(missing)
	}
	if len(missing) > 0 {
		names := make([]string, len(missing))
		for i, t := range missing {
			names[i] = t.key()
		}
		return nil, Errorf(CodeNotFound,
			"nothing in namespace %q has ever held %s, so nothing was purged. Check the IDs and keys: memory_search, state_list, event_list and entity_list find them",
			n.name, strings.Join(names, ", ")).With("missing", names)
	}

	if need := ns.st.mergedWith(set); len(need) > 0 {
		return nil, Errorf(CodeFailedPrecondition,
			"%s merged with entities in this purge, so nothing was purged. A merge copies the name, aliases and attributes of the merged entity "+
				"into the one it is merged into, and nothing records which values came from where; purging part of a merged entity would leave "+
				"the rest holding them. Add these to targets as entity_id and purge again: %s",
			plural(len(need), "entity was", "entities were"), strings.Join(need, ", ")).With("required", need)
	}

	b, err := ns.begin(ctx)
	if err != nil {
		return nil, err
	}
	for _, t := range targets {
		switch {
		case t.MemoryID != "" && b.st.mems[t.MemoryID] != nil:
			err = b.add(OpMemoryDelete, idImage{ID: t.MemoryID})
		case t.Key != "":
			if cur := b.st.current(t.Collection, t.Key); cur != nil && !cur.Deleted {
				err = b.add(OpStateDelete, StateDoc{
					Collection: t.Collection, Key: t.Key, Value: json.RawMessage("null"), Version: cur.Version + 1,
					Deleted: true, CreatedAt: cur.CreatedAt, UpdatedAt: b.ts, Seq: b.nextSeq(),
				})
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if err := b.add(OpHistoryPurge, purgeImage{Targets: targets, Reason: in.Reason}); err != nil {
		return nil, err
	}
	rec := b.staged[len(b.staged)-1]
	seq := rec.rec.Seq
	// The marker goes to disk before the record can, so that a crash at any
	// point after the record is durable leaves a purge that the next open
	// finishes.
	if err := ns.writePurgeMarker(seq, rec.payload); err != nil {
		return nil, Errorf(CodeInternal, "cannot start the purge of namespace %q: %v", n.name, err)
	}
	reached("purge-marker-written")
	if err := b.commit(); err != nil {
		return nil, err
	}
	// Rotating flushes the purge record and closes the segment that holds
	// it, so that every record before it can be redacted.
	if err := ns.log.Rotate(); err != nil {
		ns.broken = Errorf(CodeUnavailable,
			"namespace %q is read-only until restart: starting a new log segment failed (%v). The purge is finished when it next opens", n.name, err)
		return nil, ns.broken
	}
	reached("purge-committed")
	// From here on only files that writers do not touch are rewritten.
	if err := w.durable(); err != nil {
		return nil, err
	}
	res, err := ns.finishPurge(seq, set, reps, head)
	if err != nil {
		return nil, ns.purgeFailed(err)
	}
	return res, nil
}

// purgeFailed is the error for a purge that could not finish.
func (n *namespace) purgeFailed(err error) error {
	if errors.Is(err, wal.ErrCorrupt) {
		return damagedWhileOpen(n.name, err)
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return Errorf(CodeInternal,
		"the purge of namespace %q did not finish (%v). If its record was written, it is finished the next time the namespace opens, or by the next purge", n.name, err)
}

// stubsIn reads the log records with sequence numbers in (from, to] and
// returns, by log index, the stubs that replace those carrying a target's
// value, and which targets it found.
func (n *namespace) stubsIn(from, to uint64, set *purgeSet) (map[uint64][]byte, map[string]bool, error) {
	reps := map[uint64][]byte{}
	found := map[string]bool{}
	if to <= from {
		return reps, found, nil
	}
	err := n.log.Read(from, int(to-from), func(index uint64, payload []byte) error {
		var rec Record
		if err := json.Unmarshal(payload, &rec); err != nil {
			return fmt.Errorf("record %d cannot be decoded: %w", index+1, err)
		}
		image, err := decodeImage(&rec)
		if err != nil {
			return fmt.Errorf("record %d (%s): %w", rec.Seq, rec.Op, err)
		}
		stub, target := set.stub(image)
		if stub == nil {
			return nil
		}
		found[target] = true
		data, err := jsonx.Marshal(stub)
		if err == nil {
			rec.Data = data
			data, err = jsonx.Marshal(rec)
		}
		if err != nil {
			return fmt.Errorf("record %d: %w", rec.Seq, err)
		}
		if !bytes.Equal(data, payload) {
			reps[index] = data
		}
		return nil
	})
	return reps, found, err
}

// notInSnapshots returns the targets that no snapshot holds. The caller
// holds n.smu.
func (n *namespace) notInSnapshots(missing []PurgeTarget) []PurgeTarget {
	for _, s := range n.snaps {
		if len(missing) == 0 {
			break
		}
		st, _, err := readSnapshot(s.path, n.eng.opts.StateHistory, n.eng.vectorConfig())
		if err != nil {
			continue
		}
		kept := missing[:0]
		for _, t := range missing {
			if !st.holds(t) {
				kept = append(kept, t)
			}
		}
		missing = kept
	}
	return missing
}

// finishPurge does what follows a committed purge record at seq: it redacts
// the log records before it, rewrites the snapshots, deletes .torn files and
// evicts cached views, then removes the marker. Every step can be done again
// with the same result, which is how an interrupted purge is finished. reps
// holds stubs already worked out for records up to scanned; the rest are
// found here. The caller holds n.smu, or is opening the namespace.
func (n *namespace) finishPurge(seq uint64, set *purgeSet, reps map[uint64][]byte, scanned uint64) (*PurgeResult, error) {
	res := &PurgeResult{Seq: seq}
	if err := n.log.Rotate(); err != nil {
		return nil, err
	}
	if first := n.log.First(); scanned < first {
		scanned = first
	}
	more, _, err := n.stubsIn(scanned, seq-1, set)
	if err != nil {
		return nil, err
	}
	if reps == nil {
		reps = more
	} else {
		for k, v := range more {
			reps[k] = v
		}
	}
	res.RecordsRedacted = len(reps)
	if res.SegmentsRewritten, err = n.log.Redact(reps); err != nil {
		return nil, err
	}
	if err := n.redactSnapshots(seq, set, res); err != nil {
		return nil, err
	}
	reached("purge-snapshots-done")
	if res.TornFilesDeleted, err = removeTornFiles(n.dir); err != nil {
		return nil, err
	}
	reached("purge-torn-deleted")
	n.eng.views.purge(n)
	if err := os.Remove(filepath.Join(n.dir, purgeMarker)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := syncDir(n.dir); err != nil {
		return nil, err
	}
	reached("purge-done")
	return res, nil
}

// redactSnapshots rewrites every snapshot from before the purge at seq with
// the targets redacted, under the same name. A snapshot that cannot be read
// is deleted: it was of no use, and it may hold a value. The caller holds
// n.smu.
func (n *namespace) redactSnapshots(seq uint64, set *purgeSet, res *PurgeResult) error {
	e := n.eng
	files, err := listSnapshots(n.dir)
	if err != nil {
		return err
	}
	first := n.log.First()
	gone := map[string]bool{}
	for _, s := range files {
		if s.seq >= seq {
			continue // written after the purge: nothing to redact
		}
		st, h, err := readSnapshot(s.path, e.opts.StateHistory, e.vectorConfig())
		if err == nil && h.Seq != s.seq {
			err = badSnapshot("holds record %d but is named for %d", h.Seq, s.seq)
		}
		if err != nil || s.seq < first {
			if err != nil && !errors.Is(err, errSnapshot) {
				return fmt.Errorf("read snapshot %s: %w", s.path, err)
			}
			// Unusable, or older than the log: no reader needs it.
			if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
			gone[s.path] = true
			res.SnapshotsDeleted++
			e.log.Warn("deleted a snapshot that could not be rewritten by a purge", "namespace", n.name, "path", s.path, "reason", err)
			continue
		}
		st.redact(set)
		crc, offset := h.RecordCRC, h.RecordOffset
		if s.seq-1 >= first {
			// Redacting may have moved or changed the record the snapshot
			// was made from.
			if crc, offset, err = n.log.Frame(s.seq-1, -1); err != nil {
				return err
			}
		}
		data, err := encodeSnapshot(st, crc, offset)
		if err != nil {
			return err
		}
		if old, err := os.ReadFile(s.path); err == nil && bytes.Equal(old, data) {
			continue // already redacted
		}
		if _, err := writeSnapshotFile(n.dir, s.seq, data); err != nil {
			return fmt.Errorf("rewrite snapshot %s: %w", s.path, err)
		}
		res.SnapshotsRewritten++
	}
	if len(gone) > 0 {
		if err := syncDir(n.dir); err != nil {
			return err
		}
		kept := n.snaps[:0:0]
		for _, s := range n.snaps {
			if !gone[s.path] {
				kept = append(kept, s)
			}
		}
		n.snaps = kept
	}
	return nil
}

// removeTornFiles deletes the files in which crash recovery set aside
// incomplete writes, and returns how many there were.
func removeTornFiles(dir string) (int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	n := 0
	for _, en := range entries {
		if en.IsDir() || !strings.Contains(en.Name(), ".torn-") {
			continue
		}
		if err := os.Remove(filepath.Join(dir, en.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return n, err
		}
		n++
	}
	if n > 0 {
		return n, syncDir(dir)
	}
	return n, nil
}

// pendingPurge is the content of the marker file.
type pendingPurge struct {
	Seq    uint64 `json:"seq"`
	SHA256 string `json:"sha256"` // of the purge record's bytes in the log
}

func payloadSum(payload []byte) string {
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:])
}

// writePurgeMarker puts the marker in place durably: a temporary file,
// flushed, renamed, and the directory flushed.
func (n *namespace) writePurgeMarker(seq uint64, payload []byte) error {
	data, err := json.Marshal(pendingPurge{Seq: seq, SHA256: payloadSum(payload)})
	if err != nil {
		return err
	}
	final := filepath.Join(n.dir, purgeMarker)
	tmp := final + tmpSuffix
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, final)
	}
	if err != nil {
		os.Remove(tmp)
		return err
	}
	return syncDir(n.dir)
}

// finishPendingPurge finishes a purge whose marker is still in place: one
// that a crash or an error interrupted. If the purge record never made it
// into the log, the marker is all there is to remove. The caller holds
// n.smu, or is opening the namespace, and does not hold n.wmu.
func (n *namespace) finishPendingPurge() error {
	path := filepath.Join(n.dir, purgeMarker)
	_ = os.Remove(path + tmpSuffix)
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return Errorf(CodeInternal, "cannot read %s: %v", path, err)
	}
	var marker pendingPurge
	if err := json.Unmarshal(data, &marker); err != nil || marker.Seq == 0 {
		return Errorf(CodeFailedPrecondition,
			"namespace %q has an unreadable purge marker %s (%v); a purge may be unfinished. Move the file away to open the namespace, then repeat the purge",
			n.name, path, err)
	}
	n.mu.RLock()
	head := n.st.seq
	n.mu.RUnlock()
	var img *purgeImage
	if marker.Seq <= head && marker.Seq > n.log.First() {
		err := n.log.Read(marker.Seq-1, 1, func(_ uint64, payload []byte) error {
			if payloadSum(payload) != marker.SHA256 {
				return nil
			}
			var rec Record
			if err := json.Unmarshal(payload, &rec); err != nil {
				return err
			}
			image, err := decodeImage(&rec)
			if p, ok := image.(*purgeImage); err == nil && ok {
				img = p
			}
			return err
		})
		if err != nil {
			return n.purgeFailed(err)
		}
	}
	if img == nil {
		// The record was never committed: the purge did not happen.
		if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Errorf(CodeInternal, "cannot remove %s: %v", path, err)
		}
		return nil
	}
	n.eng.log.Warn("finishing a purge that was interrupted", "namespace", n.name, "seq", marker.Seq)
	if _, err := n.finishPurge(marker.Seq, newPurgeSet(img.Targets), nil, n.log.First()); err != nil {
		return n.purgeFailed(err)
	}
	return nil
}
