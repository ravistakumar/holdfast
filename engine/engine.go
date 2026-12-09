package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ravistakumar/holdfast/embed"
	"github.com/ravistakumar/holdfast/internal/jsonx"
	"github.com/ravistakumar/holdfast/internal/vector"
	"github.com/ravistakumar/holdfast/internal/wal"
)

// Engine owns a data directory and the namespaces in it.
type Engine struct {
	opts   Options
	limits Limits
	log    *slog.Logger
	lock   io.Closer // exclusive hold on the data directory

	mu     sync.Mutex
	slots  map[string]*slot
	closed bool
	// known holds every namespace that exists on disk or has been opened
	// since: what Options.MaxNamespaces counts. Guarded by mu.
	known map[string]struct{}

	views viewCache
}

// slot is a namespace that is open or being opened. The first caller to need
// a namespace replays its log while later callers wait on ready, so a
// namespace is never loaded twice and slow loads do not block other
// namespaces.
type slot struct {
	ready chan struct{}
	ns    *namespace
	err   error
}

// namespace is one open namespace: its log and the state derived from it.
type namespace struct {
	name string
	dir  string
	eng  *Engine
	log  *wal.Log

	// wmu serializes writers. A writer holds it from staging through apply,
	// so it may read st without mu: nothing else changes st. It is released
	// before the writer waits for its records to be flushed, so that the
	// next writers can queue theirs behind it and share the fsync (see
	// writeLock).
	wmu sync.Mutex
	// enqueued is the log position one past the last record handed to the
	// log. Guarded by wmu.
	enqueued uint64
	// mu guards st against readers. Writers take it only for the brief apply
	// step, never across the fsync, so reads are not blocked by disk I/O.
	mu sync.RWMutex
	st *state

	// broken is set when the namespace can no longer accept writes: the log
	// failed, or the namespace was closed or deleted. Guarded by wmu.
	broken error
	// gone is set once the namespace has been closed or deleted. What it
	// holds in memory is then a leftover, not the namespace of that name.
	gone atomic.Bool

	// snapSeq is the sequence number of the last snapshot written or loaded,
	// and closing stops new background snapshots. Guarded by wmu.
	snapSeq uint64
	closing bool
	// smu serializes writing snapshots and compacting, and keeps snapshot
	// files and log segments from being deleted while a time-travel read
	// uses them (it takes smu for reading). It is taken before wmu.
	smu   sync.RWMutex
	snaps []snapMeta // snapshot files on disk, oldest first; guarded by smu
	// snapping is set while a background snapshot runs; bg waits for it.
	snapping atomic.Bool
	bg       sync.WaitGroup

	// purgeGen counts purges, so that a time-travel view built while one ran
	// is not cached. Guarded by Engine.views.mu.
	purgeGen uint64
}

// Open opens the data directory in opts.Dir, creating it if needed.
// Namespaces are loaded on first use, not here.
func Open(opts Options) (*Engine, error) {
	if opts.Dir == "" {
		return nil, Errorf(CodeInvalidArgument, "a data directory is required")
	}
	if err := os.MkdirAll(filepath.Join(opts.Dir, "namespaces"), 0o700); err != nil {
		return nil, Errorf(CodeInternal, "cannot create data directory: %v", err)
	}
	lock, err := lockDir(filepath.Join(opts.Dir, "LOCK"))
	if err != nil {
		return nil, Errorf(CodeFailedPrecondition,
			"data directory %s is in use by another Holdfast process (%v)", opts.Dir, err)
	}
	if opts.StateHistory <= 0 {
		opts.StateHistory = defaultStateHistory
	}
	if opts.ViewCache <= 0 {
		opts.ViewCache = defaultViewCache
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	// A deleted namespace is moved to trash and then removed. Anything still
	// in trash was left by a process that stopped in between, and it is data
	// somebody asked to have deleted.
	if err := os.RemoveAll(filepath.Join(opts.Dir, "trash")); err != nil {
		logger.Warn("files of a deleted namespace could not be removed", "path", filepath.Join(opts.Dir, "trash"), "error", err)
	}
	// The directory entries created above must survive a crash, or the
	// namespaces written under them would vanish with them.
	if err := syncDir(opts.Dir); err != nil {
		lock.Close()
		return nil, Errorf(CodeInternal, "cannot flush data directory %s: %v", opts.Dir, err)
	}
	known, err := existingNamespaces(opts.Dir)
	if err != nil {
		lock.Close()
		return nil, err
	}
	return &Engine{
		opts:   opts,
		limits: opts.Limits.withDefaults(),
		log:    logger,
		lock:   lock,
		slots:  make(map[string]*slot),
		known:  known,
		views:  viewCache{max: opts.ViewCache},
	}, nil
}

// existingNamespaces returns the namespaces in the data directory that hold
// records. A directory without one is what a rejected first write leaves
// behind, and is not a namespace.
func existingNamespaces(dir string) (map[string]struct{}, error) {
	entries, err := os.ReadDir(filepath.Join(dir, "namespaces"))
	if err != nil {
		return nil, Errorf(CodeInternal, "cannot list namespaces: %v", err)
	}
	known := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() && ValidateNamespace(name) == nil && !wal.Empty(filepath.Join(dir, "namespaces", name)) {
			known[name] = struct{}{}
		}
	}
	return known, nil
}

// Close flushes and closes every open namespace and releases the data
// directory. In-flight writes finish first.
func (e *Engine) Close() error {
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil
	}
	e.closed = true
	slots := make([]*slot, 0, len(e.slots))
	for _, sl := range e.slots {
		slots = append(slots, sl)
	}
	e.slots = make(map[string]*slot)
	e.mu.Unlock()

	var first error
	for _, sl := range slots {
		<-sl.ready
		if sl.ns != nil {
			if err := sl.ns.shut(Errorf(CodeUnavailable, "the engine is closed"), true); err != nil && first == nil {
				first = err
			}
		}
	}
	if err := e.lock.Close(); err != nil && first == nil {
		first = err
	}
	return first
}

// Embedder returns the configured embedder, or nil.
func (e *Engine) Embedder() embed.Embedder { return e.opts.Embedder }

// Limits returns the value-size limits in effect.
func (e *Engine) Limits() Limits { return e.limits }

func (e *Engine) embedderID() string {
	if e.opts.Embedder == nil {
		return ""
	}
	return e.opts.Embedder.ID()
}

// now returns the commit clock reading: UTC, at microsecond precision so that
// timestamps survive a round trip through any JSON client.
func (e *Engine) now() time.Time {
	t := time.Now()
	if e.opts.Now != nil {
		t = e.opts.Now()
	}
	return t.UTC().Truncate(time.Microsecond)
}

func (e *Engine) nsDir(name string) string {
	return filepath.Join(e.opts.Dir, "namespaces", name)
}

// open returns the named namespace, loading it if necessary. When create is
// false and nothing has ever been written to the namespace, it returns
// (nil, nil): reading a namespace must not bring it into existence.
func (e *Engine) open(name string, create bool) (*namespace, error) {
	if err := ValidateNamespace(name); err != nil {
		return nil, err
	}
	e.mu.Lock()
	if e.closed {
		e.mu.Unlock()
		return nil, Errorf(CodeUnavailable, "the engine is closed")
	}
	if sl, ok := e.slots[name]; ok {
		e.mu.Unlock()
		<-sl.ready
		return sl.ns, sl.err
	}
	dir := e.nsDir(name)
	if !create && wal.Empty(dir) {
		// Nothing was ever written here. A directory without a record (left
		// by a rejected first write) is not a namespace either: a read does
		// not load it, so it holds no file open and needs no room under
		// MaxNamespaces, which counts the same way.
		e.mu.Unlock()
		return nil, nil
	}
	// Every namespace that is loaded keeps its log file open, so the limit
	// on namespaces is also what bounds open files. Namespaces that already
	// exist always open, even if the limit was lowered below their number.
	// A namespace whose first write was refused stays loaded, and so stays
	// counted, until the engine closes.
	if _, ok := e.known[name]; !ok {
		if create && e.opts.MaxNamespaces > 0 && len(e.known) >= e.opts.MaxNamespaces {
			e.mu.Unlock()
			return nil, Errorf(CodeFailedPrecondition,
				"cannot create namespace %q: the data directory has reached its limit of %d namespaces. "+
					"Write to an existing namespace (namespace_list names them), delete one that is no longer needed with namespace_delete, "+
					"or ask the operator to raise the limit", name, e.opts.MaxNamespaces)
		}
		e.known[name] = struct{}{}
	}
	sl := &slot{ready: make(chan struct{})}
	e.slots[name] = sl
	e.mu.Unlock()

	sl.ns, sl.err = e.load(name, dir)
	if sl.err != nil {
		// Forget the failure so that a later call retries, for example after
		// an operator has repaired the directory.
		e.mu.Lock()
		if e.slots[name] == sl {
			delete(e.slots, name)
		}
		e.mu.Unlock()
	}
	close(sl.ready)
	return sl.ns, sl.err
}

// load opens a namespace's log and rebuilds its state by replaying it.
func (e *Engine) load(name, dir string) (*namespace, error) {
	start := time.Now()
	_, statErr := os.Stat(dir)
	created := errors.Is(statErr, fs.ErrNotExist)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, Errorf(CodeInternal, "cannot create namespace %q: %v", name, err)
	}
	// The namespace's own directory entry has to be on disk before a write
	// to it is acknowledged. An existing directory may have been created by
	// a process that died before flushing it, so when every write is meant
	// to survive power loss, flush it again rather than assume.
	if created || e.opts.Sync == SyncAlways {
		if err := syncDir(filepath.Dir(dir)); err != nil {
			return nil, Errorf(CodeInternal, "cannot flush the directory of namespace %q: %v", name, err)
		}
	}
	log, err := wal.Open(dir, wal.Options{
		SegmentSize:  e.opts.SegmentSize,
		Sync:         e.opts.Sync,
		SyncInterval: e.opts.SyncEvery,
	})
	if err != nil {
		if errors.Is(err, wal.ErrCorrupt) {
			return nil, damagedLog(name, err)
		}
		return nil, Errorf(CodeInternal, "cannot open the log of namespace %q: %v", name, err)
	}
	if dropped := log.Dropped(); dropped > 0 {
		e.log.Warn("cut an incomplete write off the end of the log (expected after a crash); the bytes were kept beside it in a .torn file",
			"namespace", name, "bytes", dropped)
	}
	snaps, err := listSnapshots(dir)
	if err != nil {
		log.Close()
		return nil, Errorf(CodeInternal, "cannot list the snapshots of namespace %q: %v", name, err)
	}
	st, snaps, err := e.loadSnapshot(name, log, snaps)
	if err != nil {
		log.Close()
		return nil, err
	}
	fromSnapshot := st.seq
	if err := replay(log, st, nil); err != nil {
		log.Close()
		if errors.Is(err, wal.ErrCorrupt) {
			return nil, damagedLog(name, err)
		}
		return nil, Errorf(CodeInternal, "cannot replay the log of namespace %q: %v", name, err)
	}
	ns := &namespace{name: name, dir: dir, eng: e, log: log, st: st, snaps: snaps, snapSeq: fromSnapshot}
	// A purge that a crash interrupted is finished before anyone reads.
	if err := ns.finishPendingPurge(); err != nil {
		log.Close()
		return nil, err
	}
	e.log.Debug("namespace loaded", "namespace", name, "records", st.seq, "from_snapshot", fromSnapshot, "took", time.Since(start))
	return ns, nil
}

// loadSnapshot returns the state to replay the log onto: the newest snapshot
// that is intact and belongs to this log, or an empty state if there is none
// and the log starts at its first record. A snapshot that cannot be used is
// skipped with a warning. While the log is whole it is deleted too: it is
// derived data, and the next one is written from the state rebuilt here. Once
// compaction has run it is left where it is for an operator to look at,
// because it may hold history the log no longer has. It also returns the
// snapshots that remain usable, with their commit times, for time travel and
// compaction.
func (e *Engine) loadSnapshot(name string, log *wal.Log, snaps []snapMeta) (*state, []snapMeta, error) {
	first := log.First()
	var problems []string
	discard := func(s snapMeta, err error) {
		problems = append(problems, fmt.Sprintf("%s: %v", filepath.Base(s.path), err))
		e.log.Warn("ignoring a snapshot that cannot be used; the namespace is rebuilt from an older one or from the log",
			"namespace", name, "path", s.path, "reason", err)
		if first == 0 {
			_ = os.Remove(s.path)
		}
	}
	var st *state
	var kept []snapMeta
	for i := len(snaps) - 1; i >= 0; i-- {
		s := snaps[i]
		if s.seq < first {
			// Older than the log: compaction stopped before deleting it.
			_ = os.Remove(s.path)
			continue
		}
		if st == nil {
			loaded, h, err := readSnapshot(s.path, e.opts.StateHistory, e.vectorConfig())
			if err == nil && h.Seq != s.seq {
				err = badSnapshot("holds record %d but is named for %d", h.Seq, s.seq)
			}
			if err == nil {
				err = checkAgainstLog(log, h)
			}
			if err != nil {
				if !errors.Is(err, errSnapshot) {
					return nil, nil, Errorf(CodeInternal, "cannot read snapshot %s of namespace %q: %v", s.path, name, err)
				}
				discard(s, err)
				continue
			}
			st, s.ts = loaded, h.TS
		} else {
			// Older snapshots are kept for time travel and as compaction
			// bases. Only their headers are read now; the rest is checked
			// when one is used.
			h, err := readSnapshotHeader(s.path)
			if err != nil {
				discard(s, err)
				continue
			}
			s.ts = h.TS
		}
		kept = append(kept, s)
	}
	for i, j := 0, len(kept)-1; i < j; i, j = i+1, j-1 {
		kept[i], kept[j] = kept[j], kept[i]
	}
	if st != nil {
		return st, kept, nil
	}
	if first > 0 {
		reason := "there are none"
		if len(problems) > 0 {
			reason = strings.Join(problems, "; ")
		}
		return nil, nil, damagedLog(name, fmt.Errorf("the log starts at record %d because earlier records were compacted, "+
			"but no snapshot that covers them can be used (%s). Restore the namespace directory from a backup",
			first+1, reason))
	}
	return e.newState(), kept, nil
}

// damagedLog is the error for a namespace whose log holds damage that is not
// an interrupted write. The log is left as it is: choosing between a backup
// and losing records is the operator's decision, and the message says how to
// do either.
func damagedLog(name string, err error) *Error {
	return Errorf(CodeFailedPrecondition,
		"the log of namespace %q is damaged and has been left untouched; the namespace is unavailable until it is repaired, other namespaces are not affected. %v",
		name, err).With("namespace", name)
}

// damagedWhileOpen is the error for damage found in the log of a namespace
// that is already loaded. What is in memory is unaffected, so the namespace
// keeps serving its current data; what can no longer be had is its past.
func damagedWhileOpen(name string, err error) *Error {
	return Errorf(CodeFailedPrecondition,
		"the log of namespace %q is damaged on disk and cannot be read back, so its history is unavailable. "+
			"Its current data is still served from memory, but the namespace will not open after a restart: "+
			"restore its directory from a backup while this process is stopped. %v",
		name, err).With("namespace", name)
}

// replay applies the log's records after st.seq to st in order. If stop is
// non-nil, replay ends before the first record for which it returns true.
func replay(log *wal.Log, st *state, stop func(*Record) bool) error {
	return log.Read(st.seq, math.MaxInt, func(index uint64, payload []byte) error {
		var rec Record
		if err := json.Unmarshal(payload, &rec); err != nil {
			return fmt.Errorf("record %d cannot be decoded: %w", index+1, err)
		}
		if stop != nil && stop(&rec) {
			return wal.ErrStop
		}
		return st.apply(&rec)
	})
}

// shut stops the namespace from accepting writes and closes its log. Writers
// in flight finish first, and so does a background snapshot. With snapshot,
// a last snapshot is written first if anything was written since the one
// before, so that the next start replays nothing.
func (n *namespace) shut(reason error, snapshot bool) error {
	n.wmu.Lock()
	n.closing = true
	n.wmu.Unlock()
	n.bg.Wait()
	// Holding smu also waits for a namespace_compact in progress, so that
	// nothing writes into the directory after it has been closed or deleted.
	n.smu.Lock()
	defer n.smu.Unlock()
	if snapshot && n.eng.snapshotEvery() > 0 && !n.gone.Load() {
		n.wmu.Lock()
		ok := n.broken == nil
		n.wmu.Unlock()
		if ok {
			if _, err := n.snapshotAndCompactLocked(false); err != nil {
				n.eng.log.Warn("no snapshot at shutdown; the next start replays more of the log", "namespace", n.name, "error", err)
			}
		}
	}
	n.wmu.Lock()
	defer n.wmu.Unlock()
	if n.broken == nil {
		n.broken = reason
	}
	n.gone.Store(true)
	return n.log.Close()
}

// NamespaceInfo names a namespace in a listing.
type NamespaceInfo struct {
	Name   string `json:"name"`
	Loaded bool   `json:"loaded" desc:"Whether the namespace is currently held in memory."`
}

// Namespaces lists every namespace that has been written to, by name.
func (e *Engine) Namespaces() ([]NamespaceInfo, error) {
	entries, err := os.ReadDir(filepath.Join(e.opts.Dir, "namespaces"))
	if err != nil {
		return nil, Errorf(CodeInternal, "cannot list namespaces: %v", err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]NamespaceInfo, 0, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !entry.IsDir() || ValidateNamespace(name) != nil || !e.holdsRecords(name) {
			continue
		}
		_, loaded := e.slots[name]
		out = append(out, NamespaceInfo{Name: name, Loaded: loaded})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// holdsRecords reports whether anything has been written to the namespace. A
// namespace exists from its first record on: a directory without one is what
// a rejected first write leaves behind, and counts as nothing. The caller
// holds e.mu.
func (e *Engine) holdsRecords(name string) bool {
	if sl, ok := e.slots[name]; ok {
		select {
		case <-sl.ready:
			if sl.ns != nil {
				sl.ns.mu.RLock()
				defer sl.ns.mu.RUnlock()
				return sl.ns.st.seq > 0
			}
		default: // still loading; judge by the files
		}
	}
	return !wal.Empty(e.nsDir(name))
}

// DeleteNamespace permanently removes a namespace and everything in it,
// including its history. It reports whether the namespace existed.
func (e *Engine) DeleteNamespace(_ context.Context, name string) (bool, error) {
	if err := ValidateNamespace(name); err != nil {
		return false, err
	}
	e.mu.Lock()
	for {
		if e.closed {
			e.mu.Unlock()
			return false, Errorf(CodeUnavailable, "the engine is closed")
		}
		sl, ok := e.slots[name]
		if !ok {
			break
		}
		// Wait for a load in progress without holding the engine lock, then
		// check that the slot is still the current one.
		e.mu.Unlock()
		<-sl.ready
		e.mu.Lock()
		if e.slots[name] != sl {
			continue
		}
		if sl.ns != nil {
			_ = sl.ns.shut(Errorf(CodeNotFound, "namespace %q was deleted", name), false)
			e.views.forget(sl.ns)
		}
		delete(e.slots, name)
		break
	}
	// Still holding the engine lock: nobody can reopen the directory between
	// closing its log and moving it away.
	dir := e.nsDir(name)
	root := filepath.Dir(dir)
	trash := filepath.Join(e.opts.Dir, "trash")
	doomed := filepath.Join(trash, name+"."+strconv.FormatInt(time.Now().UnixNano(), 36))
	existed := !wal.Empty(dir) // a directory without a record never was a namespace
	moved := true
	err := os.MkdirAll(trash, 0o700)
	if err == nil {
		err = os.Rename(dir, doomed)
	}
	if errors.Is(err, fs.ErrNotExist) {
		existed, moved, err = false, false, nil
	}
	if err == nil && moved {
		// The delete is acknowledged only once the namespace can no longer
		// come back after a crash.
		err = syncDir(root)
	}
	if err == nil {
		delete(e.known, name)
	}
	e.mu.Unlock()
	if err != nil {
		return false, Errorf(CodeInternal, "cannot delete namespace %q: %v", name, err)
	}
	if moved {
		if err := os.RemoveAll(doomed); err != nil {
			e.log.Warn("namespace deleted, but its files could not be removed; they will be removed at the next start",
				"path", doomed, "error", err)
		}
	}
	return existed, nil
}

// Namespace returns a handle on the named namespace. The handle is cheap and
// does no I/O; the namespace is loaded on first use and created by its first
// write. An invalid name is reported by the first operation.
func (e *Engine) Namespace(name string) *Namespace {
	return &Namespace{e: e, name: name}
}

// Namespace is a handle for reading and writing one namespace. It is safe for
// concurrent use.
type Namespace struct {
	e    *Engine
	name string
}

// Name returns the namespace's name.
func (n *Namespace) Name() string { return n.name }

// --- the write path ---------------------------------------------------------

// batch stages the records of one write. Records are built and validated
// against the current state first; only if all of that succeeds is anything
// written, and only after the write is durable is anything applied.
type batch struct {
	ns     *namespace
	st     *state // read-only while staging
	ts     time.Time
	actor  string
	staged []stagedRecord

	// Effects of records staged earlier in this same batch, for the few
	// cases where a later record depends on them.
	newEnts map[string]*Entity // entities being created, by name key
	meta    *metaImage         // vector space being bound
}

// stagedRecord is a record that is ready to be logged: the bytes that will be
// written, and what those bytes decode to.
type stagedRecord struct {
	payload []byte
	rec     Record // decoded from payload; its Data has been turned into image
	image   any
}

// begin starts a write. The caller must hold n.wmu.
func (n *namespace) begin(ctx context.Context) (*batch, error) {
	if err := ctx.Err(); err != nil {
		return nil, Errorf(CodeUnavailable, "request cancelled: %v", err)
	}
	if n.broken != nil {
		return nil, n.broken
	}
	ts := n.eng.now()
	if ts.Before(n.st.lastTS) {
		// The wall clock stepped backwards. Commit times never decrease
		// along the log; time travel depends on it.
		ts = n.st.lastTS
	}
	return &batch{ns: n, st: n.st, ts: ts, actor: ActorFrom(ctx)}, nil
}

// nextSeq is the sequence number the next staged record will get.
func (b *batch) nextSeq() uint64 { return b.st.seq + uint64(len(b.staged)) + 1 }

// add stages one record carrying the complete image of what it changes.
func (b *batch) add(op string, image any) error {
	data, err := jsonx.Marshal(image)
	if err != nil {
		return Errorf(CodeInvalidArgument, "value cannot be encoded as JSON: %v", err)
	}
	payload, err := jsonx.Marshal(Record{Seq: b.nextSeq(), TS: b.ts, Op: op, Actor: b.actor, Data: data})
	if err != nil {
		return Errorf(CodeInvalidArgument, "value cannot be encoded as JSON: %v", err)
	}
	if len(payload) > wal.MaxRecordSize {
		return Errorf(CodePayloadTooLarge, "record is %d bytes; the limit is %d", len(payload), wal.MaxRecordSize)
	}
	// Whatever is logged has to be readable by replay, forever. Encoding and
	// decoding are not exact inverses (a number can be written that does not
	// fit the type it is read into), so decode these very bytes now, while
	// the write can still be refused. After the append it would be too late:
	// the record would be durable and the namespace could never open again.
	// The decoded value is what commit applies, so nothing is decoded twice.
	sr := stagedRecord{payload: payload}
	err = json.Unmarshal(payload, &sr.rec)
	if err == nil {
		sr.image, err = decodeImage(&sr.rec)
	}
	if err != nil {
		return Errorf(CodeInvalidArgument,
			"value cannot be stored: it does not survive being written as JSON and read back (%v)", err)
	}
	sr.rec.Data = nil
	b.staged = append(b.staged, sr)
	return nil
}

// commit hands the staged records to the log and applies them. What is
// applied was decoded from the very bytes that are logged, by the code replay
// uses after a restart. The caller must hold n.wmu, and must not report the
// write as done until writeLock.durable (or namespace.flushed) has returned
// nil: the records are visible to readers from here on, but only durable
// once the log has flushed them, together with those of any writers queued
// alongside.
func (b *batch) commit() error {
	if len(b.staged) == 0 {
		return nil
	}
	n := b.ns
	payloads := make([][]byte, len(b.staged))
	for i := range b.staged {
		payloads[i] = b.staged[i].payload
	}
	first, err := n.log.Enqueue(payloads...)
	if err != nil {
		// The log refuses further appends after a failed write, because what
		// reached the disk is unknown until it is reopened and validated.
		n.broken = Errorf(CodeUnavailable,
			"namespace %q is read-only until restart: a write to its log failed (%v)", n.name, err)
		n.eng.log.Error("log write failed; namespace is now read-only", "namespace", n.name, "error", err)
		return n.broken
	}
	if first != n.st.seq {
		n.broken = Errorf(CodeInternal, "namespace %q: log position %d does not match state sequence %d", n.name, first, n.st.seq)
		return n.broken
	}
	n.enqueued = first + uint64(len(payloads))
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := range b.staged {
		if err := n.st.applyImage(&b.staged[i].rec, b.staged[i].image); err != nil {
			// A record that staging accepted but apply rejects is a bug. The
			// record is durable, so memory and log now disagree; stop writes
			// rather than build on a state that replay would not reproduce.
			n.broken = Errorf(CodeInternal, "namespace %q: a committed record could not be applied: %v", n.name, err)
			n.eng.log.Error("committed record could not be applied", "namespace", n.name, "error", err)
			return n.broken
		}
	}
	n.maybeSnapshot()
	return nil
}

// writeLock is a writer's hold on a namespace. Writers take it, stage and
// commit, build their answer from the state, and then call durable, which
// lets the next writer in before waiting for the flush. That is what lets
// concurrent writes share one fsync instead of each paying for its own.
type writeLock struct {
	n    *namespace
	held bool
}

// lockWrites takes the namespace's write lock. Pair it with a deferred
// unlock; the success path ends with durable.
func (n *namespace) lockWrites() writeLock {
	n.wmu.Lock()
	return writeLock{n: n, held: true}
}

// unlock releases the write lock if it is still held.
func (w *writeLock) unlock() {
	if w.held {
		w.held = false
		w.n.wmu.Unlock()
	}
}

// durable releases the write lock and returns once everything committed
// under it is on stable storage.
func (w *writeLock) durable() error {
	upto := w.n.enqueued
	w.unlock()
	return w.n.waitDurable(upto)
}

// flushed returns once every record committed so far is on stable storage,
// for writers that commit under a lock they manage themselves. The caller
// must not hold n.wmu.
func (n *namespace) flushed() error {
	n.wmu.Lock()
	upto := n.enqueued
	n.wmu.Unlock()
	return n.waitDurable(upto)
}

// waitDurable waits for the log to flush every record below upto. If the
// flush fails, the records may be lost although readers have seen them, so
// the namespace stops taking writes until a restart replays what the log
// really holds.
func (n *namespace) waitDurable(upto uint64) error {
	err := n.log.SyncTo(upto)
	if err == nil {
		return nil
	}
	n.wmu.Lock()
	defer n.wmu.Unlock()
	if n.broken == nil {
		n.broken = Errorf(CodeUnavailable,
			"namespace %q is read-only until restart: flushing its log failed (%v), so its latest writes may not have been stored", n.name, err)
		n.eng.log.Error("log flush failed; namespace is now read-only", "namespace", n.name, "error", err)
	}
	return n.broken
}

// newState returns an empty state configured as this engine's options say.
func (e *Engine) newState() *state {
	st := newState(e.opts.StateHistory)
	st.vecCfg = e.vectorConfig()
	return st
}

// vectorConfig is how vector indexes search.
func (e *Engine) vectorConfig() vector.Config {
	return vector.Config{Exact: e.opts.ExactVectorSearch, MinTrain: e.opts.VectorIndexMinSize}
}

// --- time travel ------------------------------------------------------------

// viewCache keeps the most recently used time-travel snapshots. Building one
// means replaying the log up to that point, so repeated questions about the
// same moment should not pay for it twice.
type viewCache struct {
	mu      sync.Mutex
	max     int
	entries []viewEntry // most recently used last
}

// A cache entry belongs to one incarnation of a namespace, not to its name:
// a namespace that is deleted and created again under the same name shares
// nothing with the old one, and a reader that was still replaying the old log
// may file its snapshot after the delete.
type viewEntry struct {
	ns  *namespace
	key string
	st  *state
}

func (c *viewCache) get(ns *namespace, key string) *state {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, en := range c.entries {
		if en.ns == ns && en.key == key {
			c.entries = append(append(c.entries[:i:i], c.entries[i+1:]...), en)
			return en.st
		}
	}
	return nil
}

func (c *viewCache) put(ns *namespace, key string, st *state, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if ns.purgeGen != gen {
		// Built from a history that a purge has changed since.
		return
	}
	if ns.gone.Load() {
		// Closed or deleted while the snapshot was being built. Nobody will
		// ask for it again, and a deleted namespace's data should not be
		// kept around. Checked under the lock so that this cannot slip in
		// behind the forget that follows a delete.
		return
	}
	c.entries = append(c.entries, viewEntry{ns, key, st})
	if len(c.entries) > c.max {
		c.entries = append([]viewEntry(nil), c.entries[len(c.entries)-c.max:]...)
	}
}

// generation returns the namespace's purge count, to pass to put.
func (c *viewCache) generation(ns *namespace) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return ns.purgeGen
}

// purge evicts every view of the namespace and keeps views being built now
// from being cached: they may hold values the purge removed.
func (c *viewCache) purge(ns *namespace) {
	c.mu.Lock()
	ns.purgeGen++
	c.mu.Unlock()
	c.forget(ns)
}

func (c *viewCache) forget(ns *namespace) {
	c.mu.Lock()
	defer c.mu.Unlock()
	kept := make([]viewEntry, 0, len(c.entries))
	for _, en := range c.entries {
		if en.ns != ns {
			kept = append(kept, en)
		}
	}
	c.entries = kept
}

// snapshot returns the namespace's state as of a past point. Snapshots are
// immutable and shared between readers. When the point is the present there
// is nothing to rebuild: it returns nil and head, the sequence number the
// namespace was at, so that the caller can tell if it has moved on since.
func (e *Engine) snapshot(n *namespace, asOf AsOf) (st *state, head uint64, err error) {
	if asOf.Time != nil && asOf.Seq != nil {
		return nil, 0, Errorf(CodeInvalidArgument, "set as_of or as_of_seq, not both")
	}
	n.mu.RLock()
	curSeq, curTS := n.st.seq, n.st.lastTS
	n.mu.RUnlock()

	var key string
	var stop func(*Record) bool
	switch {
	case asOf.Seq != nil:
		seq := *asOf.Seq
		if seq > curSeq {
			return nil, 0, Errorf(CodeInvalidArgument,
				"as_of_seq %d is ahead of the latest write (%d)", seq, curSeq).With("latest_seq", curSeq)
		}
		if seq == curSeq {
			return nil, curSeq, nil
		}
		key = "s" + strconv.FormatUint(seq, 10)
		stop = func(r *Record) bool { return r.Seq > seq }
	case asOf.Time != nil:
		t := *asOf.Time
		if !t.Before(curTS) {
			return nil, curSeq, nil
		}
		// Seconds and nanoseconds separately: a single nanosecond count
		// wraps around every 584 years and would give two moments one key.
		key = "t" + strconv.FormatInt(t.Unix(), 10) + "." + strconv.Itoa(t.Nanosecond())
		stop = func(r *Record) bool { return r.TS.After(t) }
	default:
		return nil, curSeq, nil
	}
	if st := e.views.get(n, key); st != nil {
		return st, 0, nil
	}
	gen := e.views.generation(n)
	st, err = e.rebuild(n, asOf, stop)
	if err != nil {
		return nil, 0, err
	}
	e.views.put(n, key, st, gen)
	return st, 0, nil
}

// rebuild builds the state at a past point: from the newest snapshot at or
// before it, or from the first record, then forward through the log until
// stop. A point before what compaction kept is an error, never an answer
// built from a partial history.
func (e *Engine) rebuild(n *namespace, asOf AsOf, stop func(*Record) bool) (*state, error) {
	// Snapshot files and log segments are not deleted while this holds smu.
	n.smu.RLock()
	defer n.smu.RUnlock()
	oldest, oldestTS := n.horizonLocked()
	if oldest > 0 {
		switch {
		case asOf.Seq != nil && *asOf.Seq < oldest:
			return nil, e.beforeHorizon(n, fmt.Sprintf("as_of_seq %d", *asOf.Seq), oldest, oldestTS)
		case asOf.Time != nil && oldestTS != nil && asOf.Time.Before(*oldestTS):
			n.mu.RLock()
			created := n.st.createdAt
			n.mu.RUnlock()
			if asOf.Time.Before(created) {
				// Before the namespace's first record it was empty, and that
				// is still known after compaction.
				return e.newState(), nil
			}
			return nil, e.beforeHorizon(n, "as_of "+asOf.Time.Format(time.RFC3339Nano), oldest, oldestTS)
		}
	}

	var st *state
	first := n.log.First()
	for i := len(n.snaps) - 1; i >= 0 && st == nil; i-- {
		s := n.snaps[i]
		if s.seq < first ||
			(asOf.Seq != nil && s.seq > *asOf.Seq) ||
			(asOf.Time != nil && s.ts.After(*asOf.Time)) {
			continue
		}
		loaded, h, err := readSnapshot(s.path, e.opts.StateHistory, e.vectorConfig())
		if err == nil && h.Seq != s.seq {
			err = badSnapshot("holds record %d but is named for %d", h.Seq, s.seq)
		}
		if err != nil {
			e.log.Warn("a snapshot could not be used for a time-travel read; trying an older one", "namespace", n.name, "path", s.path, "reason", err)
			continue
		}
		st = loaded
	}
	if st == nil {
		if first > 0 {
			return nil, damagedWhileOpen(n.name, fmt.Errorf("no snapshot from which to rebuild the requested point can be read, "+
				"and the log before record %d was compacted", first+1))
		}
		st = e.newState()
	}
	if err := replay(n.log, st, stop); err != nil {
		switch {
		case errors.Is(err, wal.ErrClosed):
			return nil, Errorf(CodeUnavailable, "namespace %q is closed", n.name)
		case errors.Is(err, wal.ErrCorrupt):
			return nil, damagedWhileOpen(n.name, err)
		}
		return nil, Errorf(CodeInternal, "cannot rebuild namespace %q as of the requested point: %v", n.name, err)
	}
	return st, nil
}
