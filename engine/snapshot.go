package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ravistakumar/holdfast/internal/jsonx"
	"github.com/ravistakumar/holdfast/internal/textindex"
	"github.com/ravistakumar/holdfast/internal/vector"
	"github.com/ravistakumar/holdfast/internal/wal"
)

// A snapshot is the state of a namespace after one log record, written to a
// file beside the log so that opening the namespace replays only what came
// after it. It is derived from the log and checked against it, and it is
// ignored whenever there is any doubt about it: the log stays the truth. See
// "Snapshots and compaction" in ARCHITECTURE.md.
//
// File layout, all text after the magic:
//
//	HFSNAP\x00\x00\x01          magic; the last byte is the format version
//	{header}\n                 snapHeader
//	{item}\n ...               one snapItem per memory, state key, event, entity, redirect, name
//	{"end":{...}}\n            snapEnd: item count and SHA-256 of every byte before this line
const (
	snapMagic  = "HFSNAP\x00\x00\x01"
	snapPrefix = "snap-"
	snapSuffix = ".hfs"
	tmpSuffix  = ".tmp"

	// defaultSnapshotEvery is how many records are written between periodic
	// snapshots unless Options.SnapshotEvery says otherwise.
	defaultSnapshotEvery = 10000
)

type snapHeader struct {
	Format    int       `json:"format"`
	Seq       uint64    `json:"seq"`
	TS        time.Time `json:"ts"`
	CreatedAt time.Time `json:"created_at"`
	// RecordCRC and RecordOffset identify record Seq in the log, so that a
	// snapshot can be checked against the history it claims to summarize.
	RecordCRC    uint32 `json:"record_crc"`
	RecordOffset int64  `json:"record_offset"`
	// HistoryCap is the state history bound the state was built with. A
	// different bound would have kept different versions.
	HistoryCap int    `json:"history_cap"`
	Embedder   string `json:"embedder,omitempty"`
	Dims       int    `json:"dims,omitempty"`
	NamesRev   uint64 `json:"names_rev"`
	Purges     uint64 `json:"purges,omitempty"`
}

// snapItem is one line of a snapshot. Exactly one field is set.
type snapItem struct {
	Memory   *memoryImage `json:"m,omitempty"`
	Doc      *snapDoc     `json:"d,omitempty"`
	Event    *Event       `json:"e,omitempty"`
	Entity   *Entity      `json:"n,omitempty"`
	Redirect *[2]string   `json:"r,omitempty"` // merged-away ID, surviving ID
	Name     *[2]string   `json:"k,omitempty"` // name key, entity ID
}

type snapDoc struct {
	Collection string      `json:"c"`
	Key        string      `json:"k"`
	History    []*StateDoc `json:"h"` // oldest first; the last is the current version
}

type snapEnd struct {
	End struct {
		Items  int    `json:"items"`
		SHA256 string `json:"sha256"`
	} `json:"end"`
}

// snapMeta describes a snapshot file on disk.
type snapMeta struct {
	seq  uint64
	ts   time.Time
	path string
}

func snapName(seq uint64) string { return fmt.Sprintf("%s%020d%s", snapPrefix, seq, snapSuffix) }

// listSnapshots returns the snapshot files in dir, oldest first, by name.
// Leftover temporary files from a write that was interrupted are removed.
func listSnapshots(dir string) ([]snapMeta, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []snapMeta
	for _, en := range entries {
		name := en.Name()
		if !strings.HasPrefix(name, snapPrefix) || en.IsDir() {
			continue
		}
		if strings.HasSuffix(name, snapSuffix+tmpSuffix) {
			// Never renamed into place, so never used: a write that a crash
			// interrupted. Removing it needs no flush; if it comes back, it is
			// removed again.
			_ = os.Remove(filepath.Join(dir, name))
			continue
		}
		if !strings.HasSuffix(name, snapSuffix) {
			continue
		}
		seq, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, snapPrefix), snapSuffix), 10, 64)
		if err != nil {
			continue
		}
		out = append(out, snapMeta{seq: seq, path: filepath.Join(dir, name)})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].seq < out[j].seq })
	return out, nil
}

// encodeSnapshot serializes st. crc and offset identify record st.seq in the
// log. The caller must keep st from changing while this runs.
func encodeSnapshot(st *state, crc uint32, offset int64) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteString(snapMagic)
	items := 0
	line := func(v any) error {
		b, err := jsonx.Marshal(v)
		if err != nil {
			return err
		}
		buf.Write(b)
		buf.WriteByte('\n')
		return nil
	}
	if err := line(snapHeader{
		Format: 1, Seq: st.seq, TS: st.lastTS, CreatedAt: st.createdAt,
		RecordCRC: crc, RecordOffset: offset, HistoryCap: st.historyCap,
		Embedder: st.embedder, Dims: st.dims, NamesRev: st.namesRev, Purges: st.purges,
	}); err != nil {
		return nil, err
	}
	item := func(it snapItem) error { items++; return line(it) }

	// Items are written in a fixed order so that the same state always gives
	// the same file.
	for _, id := range sortedKeys(st.mems) {
		img := &memoryImage{Memory: *st.mems[id]}
		if st.vecs != nil {
			if v, ok := st.vecs.Get(id); ok {
				img.Vec = encodeVector(v)
			}
		}
		if err := item(snapItem{Memory: img}); err != nil {
			return nil, err
		}
	}
	for _, coll := range sortedKeys(st.docs) {
		docs := st.docs[coll]
		for _, key := range sortedKeys(docs) {
			if err := item(snapItem{Doc: &snapDoc{Collection: coll, Key: key, History: docs[key].history}}); err != nil {
				return nil, err
			}
		}
	}
	for _, ev := range st.events {
		if err := item(snapItem{Event: ev}); err != nil {
			return nil, err
		}
	}
	for _, id := range sortedKeys(st.ents) {
		if err := item(snapItem{Entity: st.ents[id]}); err != nil {
			return nil, err
		}
	}
	for _, from := range sortedKeys(st.redirects) {
		if err := item(snapItem{Redirect: &[2]string{from, st.redirects[from]}}); err != nil {
			return nil, err
		}
	}
	for _, k := range sortedKeys(st.names) {
		if err := item(snapItem{Name: &[2]string{k, st.names[k]}}); err != nil {
			return nil, err
		}
	}
	var end snapEnd
	sum := sha256.Sum256(buf.Bytes())
	end.End.Items, end.End.SHA256 = items, hex.EncodeToString(sum[:])
	if err := line(end); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// errSnapshot marks a snapshot file that cannot be used. It is never damage
// to the namespace: the log still has everything the snapshot was made from,
// unless compaction has removed it, which the caller checks.
var errSnapshot = errors.New("unusable snapshot")

func badSnapshot(format string, args ...any) error {
	return fmt.Errorf("%w: %s", errSnapshot, fmt.Sprintf(format, args...))
}

// checkSnapshot verifies a snapshot file's framing and checksum and returns
// its header and items, still encoded.
func checkSnapshot(data []byte) (*snapHeader, [][]byte, error) {
	if !bytes.HasPrefix(data, []byte(snapMagic)) {
		if len(data) >= len(snapMagic) && bytes.HasPrefix(data, []byte(snapMagic[:len(snapMagic)-1])) {
			return nil, nil, badSnapshot("written in format version %d, this version of Holdfast reads %d",
				data[len(snapMagic)-1], snapMagic[len(snapMagic)-1])
		}
		return nil, nil, badSnapshot("not a snapshot file")
	}
	if len(data) == 0 || data[len(data)-1] != '\n' {
		return nil, nil, badSnapshot("incomplete: the file does not end where a snapshot ends")
	}
	cut := bytes.LastIndexByte(data[:len(data)-1], '\n')
	if cut < len(snapMagic) {
		return nil, nil, badSnapshot("incomplete: no header")
	}
	var end snapEnd
	if err := json.Unmarshal(data[cut+1:], &end); err != nil || end.End.SHA256 == "" {
		return nil, nil, badSnapshot("incomplete: no end marker")
	}
	sum := sha256.Sum256(data[:cut+1])
	if hex.EncodeToString(sum[:]) != end.End.SHA256 {
		return nil, nil, badSnapshot("checksum mismatch")
	}
	lines := bytes.Split(data[len(snapMagic):cut], []byte{'\n'})
	var h snapHeader
	if err := json.Unmarshal(lines[0], &h); err != nil {
		return nil, nil, badSnapshot("header cannot be decoded: %v", err)
	}
	if h.Format != 1 {
		return nil, nil, badSnapshot("unknown format %d", h.Format)
	}
	items := lines[1:]
	if len(items) == 1 && len(items[0]) == 0 {
		items = nil // no items: the header line was the last
	}
	if len(items) != end.End.Items {
		return nil, nil, badSnapshot("holds %d items but says %d", len(items), end.End.Items)
	}
	return &h, items, nil
}

// decodeSnapshot rebuilds a state from a snapshot file's contents. It checks
// what decodeImage checks for the same images in the log, and everything that
// ties the items together.
func decodeSnapshot(data []byte, historyCap int, vc vector.Config) (*state, *snapHeader, error) {
	h, items, err := checkSnapshot(data)
	if err != nil {
		return nil, nil, err
	}
	if h.HistoryCap != historyCap {
		return nil, nil, badSnapshot("kept %d versions of each state document, this process keeps %d", h.HistoryCap, historyCap)
	}
	if h.Dims < 0 || h.Seq == 0 {
		return nil, nil, badSnapshot("header is not valid")
	}
	st := newState(historyCap)
	st.vecCfg = vc
	st.seq, st.lastTS, st.createdAt = h.Seq, h.TS, h.CreatedAt
	st.embedder, st.dims, st.namesRev, st.purges = h.Embedder, h.Dims, h.NamesRev, h.Purges
	var index *vector.IVF
	if h.Dims > 0 {
		index = vector.NewIVF(h.Dims, vc)
		st.vecs = index
	}

	decoded, err := decodeItems(items)
	if err != nil {
		return nil, nil, err
	}
	for i := range decoded {
		it, vec := &decoded[i].item, decoded[i].vec
		switch {
		case it.Memory != nil:
			img := it.Memory
			if img.ID == "" || st.mems[img.ID] != nil {
				return nil, nil, badSnapshot("item %d: memory without an id, or twice", i+1)
			}
			if vec != nil {
				if index == nil {
					return nil, nil, badSnapshot("item %d: memory has a vector but the namespace has no vector space", i+1)
				}
				if err := index.Restore(img.ID, vec); err != nil {
					return nil, nil, badSnapshot("item %d: %v", i+1, err)
				}
			}
			m := img.Memory
			m.Embedding = nil
			st.mems[m.ID] = &m
			st.text.UpsertAnalyzed(m.ID, decoded[i].text)
		case it.Doc != nil:
			d := it.Doc
			if d.Collection == "" || d.Key == "" || len(d.History) == 0 || len(d.History) > historyCap {
				return nil, nil, badSnapshot("item %d: state document is not valid", i+1)
			}
			coll := st.docs[d.Collection]
			if coll == nil {
				coll = make(map[string]*docEntry)
				st.docs[d.Collection] = coll
			}
			for _, v := range d.History {
				if v == nil {
					return nil, nil, badSnapshot("item %d: state document is not valid", i+1)
				}
			}
			cur := d.History[len(d.History)-1]
			if cur.Collection != d.Collection || cur.Key != d.Key {
				return nil, nil, badSnapshot("item %d: state document is not valid", i+1)
			}
			coll[d.Key] = &docEntry{cur: cur, history: d.History}
			if !cur.Deleted {
				st.liveDocs++
			}
		case it.Event != nil:
			ev := it.Event
			if ev.ID == "" || st.eventByID[ev.ID] != nil {
				return nil, nil, badSnapshot("item %d: event without an id, or twice", i+1)
			}
			if n := len(st.events); n > 0 && eventBefore(ev, st.events[n-1]) {
				return nil, nil, badSnapshot("item %d: events out of order", i+1)
			}
			st.eventByID[ev.ID] = ev
			st.events = append(st.events, ev)
		case it.Entity != nil:
			if it.Entity.ID == "" {
				return nil, nil, badSnapshot("item %d: entity has no id", i+1)
			}
			st.ents[it.Entity.ID] = it.Entity
		case it.Redirect != nil:
			st.redirects[it.Redirect[0]] = it.Redirect[1]
		case it.Name != nil:
			st.names[it.Name[0]] = it.Name[1]
		default:
			return nil, nil, badSnapshot("item %d is empty", i+1)
		}
	}
	// Applying records keeps every name and redirect pointing at an entity
	// that exists; reads rely on it.
	for _, key := range sortedKeys(st.names) {
		if st.ents[st.names[key]] == nil {
			return nil, nil, badSnapshot("name %q belongs to entity %s, which is not in the snapshot", key, st.names[key])
		}
	}
	for _, from := range sortedKeys(st.redirects) {
		if st.ents[st.redirects[from]] == nil {
			return nil, nil, badSnapshot("entity %s was merged into %s, which is not in the snapshot", from, st.redirects[from])
		}
	}
	// The entity links of memories are derived: a memory is linked to the
	// entity each of its references resolves to now.
	for _, id := range sortedKeys(st.mems) {
		m := st.mems[id]
		for _, e := range m.Entities {
			st.link(st.canon(e), m.ID)
		}
	}
	return st, h, nil
}

// decodedItem is one snapshot item with the expensive parts of loading it
// done: JSON decoded and, for a memory, its vector decoded and its text
// broken into terms.
type decodedItem struct {
	item snapItem
	vec  []float32
	text textindex.Analyzed
}

// decodeItems decodes snapshot items in parallel. Only decoding is parallel:
// the caller then inserts the results into the state one by one in file
// order, so the state is the same as if it had all been done in order.
func decodeItems(items [][]byte) ([]decodedItem, error) {
	out := make([]decodedItem, len(items))
	workers := min(runtime.GOMAXPROCS(0), 1+len(items)/1024)
	errs := make([]error, workers)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := w; i < len(items); i += workers {
				d := &out[i]
				if err := json.Unmarshal(items[i], &d.item); err != nil {
					errs[w] = badSnapshot("item %d cannot be decoded: %v", i+1, err)
					return
				}
				if m := d.item.Memory; m != nil {
					vec, err := decodeVector(m.Vec)
					if err != nil {
						errs[w] = badSnapshot("item %d: %v", i+1, err)
						return
					}
					d.vec, m.Vec = vec, ""
					d.text = textindex.Analyze(m.Content)
				}
			}
		}(w)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// readSnapshotHeader reads only the header of the snapshot at path. The rest
// of the file is checked when the snapshot is used.
func readSnapshotHeader(path string) (*snapHeader, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, badSnapshot("cannot be opened: %v", err)
	}
	defer f.Close()
	buf := make([]byte, 4096)
	n, _ := io.ReadFull(f, buf)
	buf = buf[:n]
	if !bytes.HasPrefix(buf, []byte(snapMagic)) {
		return nil, badSnapshot("not a snapshot file of this format version")
	}
	line, _, ok := bytes.Cut(buf[len(snapMagic):], []byte{'\n'})
	var h snapHeader
	if !ok || json.Unmarshal(line, &h) != nil || h.Format != 1 {
		return nil, badSnapshot("header cannot be decoded")
	}
	return &h, nil
}

// readSnapshot loads the snapshot at path.
func readSnapshot(path string, historyCap int, vc vector.Config) (*state, *snapHeader, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, badSnapshot("the file is gone")
		}
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	return decodeSnapshot(data, historyCap, vc)
}

// crashPoint is called at each step of writing a snapshot and of compacting,
// with the step's name. Tests set it to capture the files a crash at that
// step would leave behind; it is nil otherwise.
var crashPoint func(step string)

func reached(step string) {
	if crashPoint != nil {
		crashPoint(step)
	}
}

// writeSnapshotFile puts data in place as the snapshot for seq in dir, so
// that after a crash the file is either absent or complete: write a temporary
// file, flush it, rename it, flush the directory.
func writeSnapshotFile(dir string, seq uint64, data []byte) (string, error) {
	final := filepath.Join(dir, snapName(seq))
	tmp := final + tmpSuffix
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		reached("snapshot-written")
		err = os.Rename(tmp, final)
	}
	if err != nil {
		os.Remove(tmp)
		return "", err
	}
	if err := syncDir(dir); err != nil {
		return "", err
	}
	reached("snapshot-in-place")
	return final, nil
}

// checkAgainstLog reports whether the snapshot described by h belongs to the
// history in log: its record must be there unless the log now starts after
// it, and must be the very record it was made from.
func checkAgainstLog(log *wal.Log, h *snapHeader) error {
	if h.Seq > log.Len() {
		return badSnapshot("covers records up to %d, but the log ends at %d (the log was cut short, by a crash or by hand)", h.Seq, log.Len())
	}
	if h.Seq < log.First() {
		return badSnapshot("ends at record %d, but the log now starts at record %d", h.Seq, log.First()+1)
	}
	if h.Seq-1 < log.First() {
		return nil // the log starts right after it: there is nothing to compare
	}
	crc, _, err := log.Frame(h.Seq-1, h.RecordOffset)
	if err != nil && h.RecordOffset > 0 {
		// A purge that a crash interrupted may have moved the record within
		// its segment; look it up without the hint.
		crc, _, err = log.Frame(h.Seq-1, -1)
	}
	if err != nil {
		return badSnapshot("record %d could not be read to check it against: %v", h.Seq, err)
	}
	if crc != h.RecordCRC {
		return badSnapshot("record %d in the log is not the one this snapshot was made from", h.Seq)
	}
	return nil
}

// --- writing snapshots and compacting -------------------------------------

// snapshotEvery is the number of records between periodic snapshots, or 0 if
// they are off.
func (e *Engine) snapshotEvery() uint64 {
	switch {
	case e.opts.SnapshotEvery < 0:
		return 0
	case e.opts.SnapshotEvery == 0:
		return defaultSnapshotEvery
	}
	return uint64(e.opts.SnapshotEvery)
}

// retains reports whether compaction is configured.
func (e *Engine) compacts() bool { return e.opts.RetainFor > 0 || e.opts.RetainRecords > 0 }

// retention describes the retention settings for error messages.
func (e *Engine) retention() string {
	var parts []string
	if e.opts.RetainFor > 0 {
		parts = append(parts, "history of the last "+e.opts.RetainFor.String())
	}
	if e.opts.RetainRecords > 0 {
		parts = append(parts, "the last "+strconv.FormatUint(e.opts.RetainRecords, 10)+" records")
	}
	return "this server keeps " + strings.Join(parts, " and ")
}

// maybeSnapshot starts a background snapshot if enough records have been
// written since the last one. The caller holds n.wmu.
func (n *namespace) maybeSnapshot() {
	every := n.eng.snapshotEvery()
	if every == 0 || n.closing || n.st.seq < n.snapSeq+every || !n.snapping.CompareAndSwap(false, true) {
		return
	}
	n.bg.Add(1)
	go func() {
		defer n.bg.Done()
		defer n.snapping.Store(false)
		if _, err := n.snapshotAndCompact(true); err != nil {
			n.eng.log.Warn("snapshot failed; the namespace keeps working from its log", "namespace", n.name, "error", err)
		}
	}()
}

// CompactResult reports what namespace_compact did.
type CompactResult struct {
	SnapshotSeq      uint64     `json:"snapshot_seq" desc:"Sequence number of the newest snapshot. Opening the namespace replays only the records after it."`
	OldestSeq        uint64     `json:"oldest_seq" desc:"The earliest point time travel can still read (as_of_seq). 0 means the whole history is kept."`
	OldestTime       *time.Time `json:"oldest_time,omitempty" desc:"Commit time of oldest_seq. Absent when the whole history is kept."`
	SegmentsDropped  int        `json:"segments_dropped" desc:"Log segment files deleted by this call."`
	BytesDropped     int64      `json:"bytes_dropped" desc:"Bytes of log deleted by this call."`
	SnapshotsDeleted int        `json:"snapshots_deleted" desc:"Older snapshot files deleted by this call."`
}

// snapshotAndCompact writes a snapshot of the namespace as it is now, unless
// one exists already, and then compacts. With rotate, the log is rotated at
// the snapshot so that a later compaction can drop everything before it.
func (n *namespace) snapshotAndCompact(rotate bool) (*CompactResult, error) {
	n.smu.Lock()
	defer n.smu.Unlock()
	if n.gone.Load() {
		return nil, wal.ErrClosed
	}
	return n.snapshotAndCompactLocked(rotate)
}

// snapshotAndCompactLocked is snapshotAndCompact for a caller that holds
// n.smu.
func (n *namespace) snapshotAndCompactLocked(rotate bool) (*CompactResult, error) {
	res := &CompactResult{}
	if err := n.writeSnapshot(rotate); err != nil {
		return nil, err
	}
	if err := n.compact(res); err != nil {
		return nil, err
	}
	res.SnapshotSeq = n.snapSeqLocked()
	res.OldestSeq, res.OldestTime = n.horizonLocked()
	return res, nil
}

// snapSeqLocked is the sequence number of the newest snapshot. The caller
// holds n.smu.
func (n *namespace) snapSeqLocked() uint64 {
	if len(n.snaps) == 0 {
		return 0
	}
	return n.snaps[len(n.snaps)-1].seq
}

// writeSnapshot writes a snapshot of the current state. The caller holds
// n.smu.
func (n *namespace) writeSnapshot(rotate bool) error {
	n.wmu.Lock()
	st := n.st
	if st.seq == 0 || st.seq == n.snapSeqLocked() {
		n.snapSeq = st.seq
		n.wmu.Unlock()
		return nil
	}
	// A snapshot must never cover a record that a crash could still take
	// away, or it would describe a history the log does not have.
	if err := n.log.Sync(); err != nil {
		n.wmu.Unlock()
		return err
	}
	crc, offset, err := n.log.Frame(st.seq-1, -1)
	if err != nil {
		n.wmu.Unlock()
		return err
	}
	// Encoding holds off writers (not readers): the state must not change
	// underneath it. The file is written after they are let go.
	data, err := encodeSnapshot(st, crc, offset)
	if err == nil && rotate {
		if err = n.log.Rotate(); err != nil {
			n.broken = Errorf(CodeUnavailable,
				"namespace %q is read-only until restart: starting a new log segment failed (%v)", n.name, err)
		}
	}
	if err == nil {
		n.snapSeq = st.seq
	}
	seq, ts := st.seq, st.lastTS
	n.wmu.Unlock()
	if err != nil {
		return err
	}
	if rotate {
		reached("rotated")
	}
	path, err := writeSnapshotFile(n.dir, seq, data)
	if err != nil {
		return fmt.Errorf("write snapshot: %w", err)
	}
	n.snaps = append(n.snaps, snapMeta{seq: seq, ts: ts, path: path})
	return nil
}

// compact drops what the retention settings no longer require: log segments
// before the base snapshot, and snapshots nobody will use. The caller holds
// n.smu.
//
// The base is the newest snapshot old enough that nothing before it needs to
// stay readable. Segments are deleted only after the base has been read back
// and found intact, because from then on it is the only copy of the history
// before it.
func (n *namespace) compact(res *CompactResult) error {
	e := n.eng
	keep := map[uint64]bool{}
	if len(n.snaps) > 0 {
		keep[n.snaps[len(n.snaps)-1].seq] = true // the newest: what the next open loads
	}
	if !e.compacts() {
		// Nothing is ever dropped; every snapshot is a cache. Keep a second
		// one in case the newest is damaged.
		if len(n.snaps) > 1 {
			keep[n.snaps[len(n.snaps)-2].seq] = true
		}
		return n.deleteSnapshots(keep, res)
	}

	n.mu.RLock()
	head := n.st.seq
	n.mu.RUnlock()
	cutoff := e.now().Add(-e.opts.RetainFor)
	base := -1
	for i, s := range n.snaps {
		if s.seq < n.log.First() {
			continue // already older than the log; cannot be a base
		}
		if e.opts.RetainFor > 0 && s.ts.After(cutoff) {
			break
		}
		if e.opts.RetainRecords > 0 && s.seq+e.opts.RetainRecords > head {
			break
		}
		base = i
	}
	next := 0 // the snapshot that will be the next base
	if base >= 0 {
		b := n.snaps[base]
		keep[b.seq] = true
		next = base + 1
		if b.seq > n.log.First() {
			if _, h, err := readSnapshot(b.path, e.opts.StateHistory, e.vectorConfig()); err != nil {
				return fmt.Errorf("compaction skipped: snapshot %s could not be read back: %w", b.path, err)
			} else if h.Seq != b.seq {
				return fmt.Errorf("compaction skipped: snapshot %s holds record %d", b.path, h.Seq)
			}
			reached("compaction-start")
			segs, bytes, err := n.log.DropBefore(b.seq)
			res.SegmentsDropped, res.BytesDropped = segs, bytes
			if err != nil {
				return fmt.Errorf("compaction stopped after deleting %d log segments: %w", segs, err)
			}
		}
	}
	if next < len(n.snaps) {
		keep[n.snaps[next].seq] = true
	}
	return n.deleteSnapshots(keep, res)
}

// deleteSnapshots removes every snapshot file not in keep. The caller holds
// n.smu.
func (n *namespace) deleteSnapshots(keep map[uint64]bool, res *CompactResult) error {
	kept := n.snaps[:0:0]
	var first error
	removed := false
	for _, s := range n.snaps {
		if keep[s.seq] {
			kept = append(kept, s)
			continue
		}
		if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			kept = append(kept, s)
			if first == nil {
				first = err
			}
			continue
		}
		removed = true
		res.SnapshotsDeleted++
		reached("snapshot-deleted")
	}
	n.snaps = kept
	if removed {
		if err := syncDir(n.dir); err != nil && first == nil {
			first = err
		}
	}
	return first
}

// horizonLocked returns the earliest point that can still be read: 0 and no
// time when the log is whole, otherwise the base snapshot's sequence number
// and commit time. The caller holds n.smu (either way).
func (n *namespace) horizonLocked() (uint64, *time.Time) {
	first := n.log.First()
	if first == 0 {
		return 0, nil
	}
	for _, s := range n.snaps {
		if s.seq >= first {
			ts := s.ts
			return s.seq, &ts
		}
	}
	// Cannot happen while the namespace is open: it opened from a snapshot
	// at or after the start of the log.
	return first, nil
}

// beforeHorizon is the error for a read of history that compaction removed.
func (e *Engine) beforeHorizon(n *namespace, what string, oldest uint64, oldestTS *time.Time) *Error {
	when := ""
	if oldestTS != nil {
		when = ", " + oldestTS.Format(time.RFC3339Nano)
	}
	err := Errorf(CodeInvalidArgument,
		"%s is before the oldest point namespace %q keeps (seq %d%s); history older than that was removed by compaction (%s). "+
			"Read a later point, or the present.", what, n.name, oldest, when, e.retention()).With("oldest_seq", oldest)
	if oldestTS != nil {
		err = err.With("oldest_time", oldestTS.Format(time.RFC3339Nano))
	}
	return err
}

// Compact writes a snapshot of the namespace now and then drops whatever the
// retention settings no longer require. It is what happens on its own every
// Options.SnapshotEvery records; calling it makes a deletion physical without
// waiting, as far as the retention settings allow.
func (n *Namespace) Compact() (*CompactResult, error) {
	ns, err := n.e.open(n.name, false)
	if err != nil {
		return nil, err
	}
	if ns == nil {
		return &CompactResult{}, nil
	}
	res, err := ns.snapshotAndCompact(true)
	if err != nil {
		if ns.gone.Load() {
			return nil, Errorf(CodeUnavailable, "namespace %q was closed or deleted during compaction", n.name)
		}
		return nil, Errorf(CodeInternal, "compacting namespace %q failed: %v", n.name, err)
	}
	return res, nil
}
