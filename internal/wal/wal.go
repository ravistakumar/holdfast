// Package wal implements the durable, append-only record log that every
// Holdfast namespace is built on.
//
// A log is a directory of segment files. Each segment starts with an 8-byte
// header and is followed by frames:
//
//	+---------------------+----------------+=================+
//	| kind+length (u32le) | crc32c (u32le) | payload (bytes) |
//	+---------------------+----------------+=================+
//
// The top two bits of the first word say how the frame was written (see the
// frame kinds below); the low 26 bits are the payload length.
//
// Records are addressed by a zero-based index that never changes. Segments are
// named after the index of their first record, so the files sort in log order.
// A log need not start at index 0: DropBefore deletes whole segments from the
// front once their records are no longer needed, and the remaining segments
// keep their names and indexes.
//
// Opening a log validates its last segment, the only one a crash can have
// left half-written. Earlier segments were flushed in full before the next
// one was started; their record counts follow from the segment names, and
// their records are checked when they are first read. Because those counts
// are trusted before the records are read, the names are checked first: no
// two may name the same index, none may lie beyond the largest index a log
// can reach, and none may imply that the segment before it holds more
// records than its size allows.
//
// Durability contract:
//
//   - Append returns only after the bytes are written and, under SyncAlways,
//     fsynced. Enqueue and SyncTo split that in two so that concurrent
//     writers share one fsync (group commit): a record is durable once a
//     SyncTo covering it has returned nil. A batch is ordered and
//     prefix-durable, not atomic: after a crash the log holds some prefix of
//     the batch, and of the batches queued after it.
//   - On open, a damaged record in the last segment is treated as a write that
//     a crash interrupted only if nothing after it proves otherwise. The proof
//     is an intact record that was written once everything before it had been
//     flushed: under SyncAlways that is the first batch of every group, so
//     damage to a record that was ever acknowledged is recognized as such
//     unless it is in the very last group. An interrupted write is copied
//     aside and the segment is truncated to the last intact record before it.
//     Any other damage is reported as ErrCorrupt and nothing is modified:
//     recovery never discards records that were safely stored.
//   - After any write or sync error the log fails closed (ErrFailed) until it
//     is reopened, because the state of the file is no longer known.
//
// A log is never rewritten, with one exception: Redact, which replaces
// records in closed segments so that a purge can remove values from the
// history. See its documentation.
package wal

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// magic opens every segment. The final byte is the format version.
	magic           = "HFWAL\x00\x00\x01"
	headerSize      = int64(len(magic))
	frameHeaderSize = 8
	segmentSuffix   = ".wal"

	// DefaultSegmentSize is the size at which a segment is closed and a new
	// one started.
	DefaultSegmentSize = 64 << 20
	// MaxRecordSize bounds a single record. It also lets recovery reject a
	// garbage length field without trying to allocate it.
	MaxRecordSize = 32 << 20
	// DefaultSyncInterval is the background fsync period under SyncInterval.
	DefaultSyncInterval = 200 * time.Millisecond

	// maxIndex bounds record indexes, and so segment names. No log comes near
	// it (2^62 records of at least minFrameSize bytes each), and staying far
	// below 2^64 means index arithmetic can never wrap around.
	maxIndex = uint64(1) << 62
	// minFrameSize is the smallest frame: a header and a one-byte record.
	minFrameSize = frameHeaderSize + 1
)

// ErrLogFull is returned when appending would take the log past the largest
// record index it supports. No real log gets there.
var ErrLogFull = errors.New("wal: log has reached the largest supported record index")

var (
	// ErrCorrupt reports damage that recovery must not repair on its own.
	ErrCorrupt = errors.New("wal: corrupt log")
	// ErrClosed is returned by operations on a closed log.
	ErrClosed = errors.New("wal: log is closed")
	// ErrFailed is returned after a write or sync error. Reopen the log to
	// recover.
	ErrFailed = errors.New("wal: log failed after a write error and must be reopened")
	// ErrTooLarge is returned when a record exceeds MaxRecordSize.
	ErrTooLarge = errors.New("wal: record exceeds the maximum size")
	// ErrEmpty is returned when a record has no payload. Empty records are
	// rejected because a run of zero bytes would otherwise parse as valid.
	ErrEmpty = errors.New("wal: record is empty")
	// ErrStop can be returned by a Read callback to end iteration early
	// without an error.
	ErrStop = errors.New("wal: stop iteration")
	// ErrCompacted is returned by Read for records before the first one the
	// log still holds: DropBefore removed them.
	ErrCompacted = errors.New("wal: records were compacted away")
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Frame kinds occupy the top two bits of a frame's length word. They record
// how the frame was written, which is what lets recovery tell an interrupted
// write from damage to data that had already reached stable storage.
const (
	// kindFirst is the first record of an Append batch.
	kindFirst uint32 = 0
	// kindInvalid is never written. Together with the reserved bits it makes
	// sure that no four bytes of text parse as a length word, which keeps the
	// search for frames in a damaged region cheap.
	kindInvalid uint32 = 1
	// kindCont is a later record of the same batch as the frame before it.
	kindCont uint32 = 2
	// kindDurable is the first record of a batch that was written when every
	// earlier byte of the log was known to be on stable storage. Finding one
	// intact proves that damage before it is not an interrupted write.
	kindDurable uint32 = 3

	kindShift  = 30
	lengthBits = 26
	lengthMask = 1<<lengthBits - 1
)

// MaxRecordSize must fit in the length bits. This fails to compile if not.
var _ [lengthMask - MaxRecordSize]struct{}

// parseLength decodes a frame's length word. problem is empty if the word can
// start a frame with at most avail payload bytes behind it, and otherwise
// says what is wrong with it.
func parseLength(word uint32, avail int64) (n int64, kind uint32, problem string) {
	kind = word >> kindShift
	n = int64(word & lengthMask)
	switch {
	case kind == kindInvalid || word&^(3<<kindShift|lengthMask) != 0 || n == 0 || n > MaxRecordSize:
		return 0, 0, "invalid frame header"
	case n > avail:
		return 0, 0, "frame runs past the end of the file"
	}
	return n, kind, ""
}

// SyncPolicy says when appended records are flushed to stable storage.
type SyncPolicy int

const (
	// SyncAlways fsyncs before Append returns. An acknowledged write survives
	// power loss. This is the default.
	SyncAlways SyncPolicy = iota
	// SyncInterval fsyncs in the background every Options.SyncInterval. A
	// crash can lose the last interval of acknowledged writes.
	SyncInterval
	// SyncNever leaves flushing to the operating system. Use it for tests and
	// bulk loads only.
	SyncNever
)

// ParseSyncPolicy converts "always", "interval" or "never" to a SyncPolicy.
// The empty string means SyncAlways.
func ParseSyncPolicy(s string) (SyncPolicy, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "always":
		return SyncAlways, nil
	case "interval":
		return SyncInterval, nil
	case "never":
		return SyncNever, nil
	}
	return SyncAlways, fmt.Errorf("unknown sync policy %q (want always, interval or never)", s)
}

func (p SyncPolicy) String() string {
	switch p {
	case SyncInterval:
		return "interval"
	case SyncNever:
		return "never"
	default:
		return "always"
	}
}

// Options configures a Log. The zero value is valid.
type Options struct {
	// SegmentSize is the size in bytes at which a new segment is started.
	// Zero means DefaultSegmentSize.
	SegmentSize int64
	// Sync is the durability policy.
	Sync SyncPolicy
	// SyncInterval is the background fsync period under SyncInterval. Zero
	// means DefaultSyncInterval.
	SyncInterval time.Duration
}

// segment is one file of the log. count, offsets and size only ever grow,
// and only while Log.mu is held.
//
// A segment that was already closed when the log was opened is not read at
// open: count comes from the name of the segment after it, and offsets are
// filled in by load on first use. Such a segment never changes again, so once
// loaded its offsets can be read without Log.mu.
type segment struct {
	path    string
	first   uint64  // index of the first record in this segment
	count   uint64  // records in this segment
	offsets []int64 // file offset of each record's frame; nil until loaded
	size    int64   // bytes of valid data, header included (file size until loaded)

	// eager segments were read when the log was opened or created since; their
	// offsets are guarded by Log.mu. The others are loaded on first use, under
	// lmu, and never change after that.
	eager  bool
	lmu    sync.Mutex
	loaded bool // guarded by lmu
}

// load reads and validates a closed segment that was not read at open. Damage
// in a closed segment is never an interrupted write, so anything wrong is
// ErrCorrupt and nothing is modified.
func (s *segment) load() error {
	s.lmu.Lock()
	defer s.lmu.Unlock()
	if s.loaded {
		return nil
	}
	f, err := os.Open(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%w: %s: segment file is missing", ErrCorrupt, s.path)
		}
		return fmt.Errorf("wal: open %s: %w", s.path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("wal: stat %s: %w", s.path, err)
	}
	if err := checkHeader(f, s.path, info.Size()); err != nil {
		return err
	}
	var offsets []int64
	end, damage, err := scanFrames(f, headerSize, info.Size(), func(off int64, _ uint32) {
		offsets = append(offsets, off)
	})
	if err != nil {
		return fmt.Errorf("wal: read %s: %w", s.path, err)
	}
	if damage != "" {
		return fmt.Errorf("%w: %s: record %d at offset %d: %s", ErrCorrupt, s.path, s.first+uint64(len(offsets)), end, damage)
	}
	if uint64(len(offsets)) != s.count {
		return fmt.Errorf("%w: %s: holds %d records, but the next segment starts at record %d, which means %d (is a segment missing?)",
			ErrCorrupt, s.path, len(offsets), s.first+s.count, s.count)
	}
	// size stays the file size, which is what end is when nothing is damaged.
	s.offsets, s.loaded = offsets, true
	return nil
}

// checkHeader verifies that a closed segment of size bytes starts with the
// log's magic.
func checkHeader(f *os.File, path string, size int64) error {
	if size < headerSize {
		return fmt.Errorf("%w: %s: incomplete header", ErrCorrupt, path)
	}
	header := make([]byte, headerSize)
	if _, err := f.ReadAt(header, 0); err != nil {
		return fmt.Errorf("wal: read %s: %w", path, err)
	}
	if string(header) != magic {
		return fmt.Errorf("%w: %s: unrecognized header (not a Holdfast log, or a newer format)", ErrCorrupt, path)
	}
	return nil
}

// Log is a segmented append-only record log. It is safe for concurrent use.
type Log struct {
	dir  string
	opts Options

	mu       sync.Mutex
	segments []*segment
	active   *os.File // append handle for the last segment
	count    uint64   // index one past the last record
	bytes    int64    // total valid bytes across segments
	dropped  int64    // bytes cut from a torn tail when the log was opened
	dirty    bool     // appended since the last fsync
	settled  bool     // every byte of the log is known to be on stable storage
	failed   error
	closed   bool

	// Group commit (SyncAlways only): see Enqueue and SyncTo.
	pending  []pendingBatch // accepted, not yet written; indexes follow count
	queued   uint64         // records in pending
	synced   uint64         // index one past the last record known to be flushed
	flushing bool           // a leader is writing or fsyncing; the file is its
	idle     *sync.Cond     // on mu; signalled when flushing ends

	stop chan struct{} // closes to stop the background syncer
	done chan struct{} // closed when the background syncer has exited

	// rmu is held for reading by Read and Frame, which read segment files
	// at offsets they looked up before, and for writing by Redact while it
	// swaps a segment file for its rewritten copy. maint keeps Redact and
	// DropBefore apart. Neither is taken while holding mu.
	rmu   sync.RWMutex
	maint sync.Mutex
}

// Open opens the log in dir, creating it if needed, and validates every
// record. See the package documentation for how damage is handled.
func Open(dir string, opts Options) (*Log, error) {
	if opts.SegmentSize <= 0 {
		opts.SegmentSize = DefaultSegmentSize
	}
	if opts.SyncInterval <= 0 {
		opts.SyncInterval = DefaultSyncInterval
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("wal: create %s: %w", dir, err)
	}
	if err := removeRedactLeftovers(dir); err != nil {
		return nil, err
	}
	files, err := segmentFiles(dir)
	if err != nil {
		return nil, err
	}

	l := &Log{dir: dir, opts: opts}
	l.idle = sync.NewCond(&l.mu)
	if len(files) > 0 {
		l.count = files[0].first // the log may start after record 0: see DropBefore
	}
	for i, sf := range files {
		path := filepath.Join(dir, sf.name)
		// Segment names are the only record counts read at open, so they are
		// checked before anything is derived from them: Holdfast writes each
		// index once, far below maxIndex.
		if sf.first > maxIndex {
			return nil, fmt.Errorf("%w: segment %s starts at record %d, beyond the largest index a log can reach (%d); the file is misnamed",
				ErrCorrupt, sf.name, sf.first, maxIndex)
		}
		if i > 0 && sf.first == files[i-1].first {
			return nil, fmt.Errorf("%w: segments %s and %s both start at record %d; one of them is misnamed",
				ErrCorrupt, files[i-1].name, sf.name, sf.first)
		}
		if i < len(files)-1 {
			// A closed segment: its records end where the next one starts.
			// Only its header is checked now; its records when first read.
			seg, err := closedSegment(path, sf.first, files[i+1].first)
			if err != nil {
				return nil, err
			}
			l.segments = append(l.segments, seg)
			l.count += seg.count
			l.bytes += seg.size
			continue
		}
		seg, dropped, err := loadSegment(path, sf.first, true)
		if err != nil {
			return nil, err
		}
		if sf.first != l.count {
			return nil, fmt.Errorf("%w: segment %s starts at record %d but %d records precede it",
				ErrCorrupt, sf.name, sf.first, l.count)
		}
		l.segments = append(l.segments, seg)
		l.count += seg.count
		l.bytes += seg.size
		l.dropped += dropped
	}
	if l.count > maxIndex {
		return nil, fmt.Errorf("%w: %s: the log ends at record %d, beyond the largest index a log can reach (%d); a segment is misnamed",
			ErrCorrupt, dir, l.count, maxIndex)
	}

	if len(l.segments) == 0 {
		if err := l.addSegment(); err != nil {
			return nil, err
		}
		l.settled = true // a new log is its header, which addSegment flushed
	} else {
		tail := l.segments[len(l.segments)-1]
		f, err := os.OpenFile(tail.path, os.O_WRONLY|os.O_APPEND, 0)
		if err != nil {
			return nil, fmt.Errorf("wal: open %s: %w", tail.path, err)
		}
		l.active = f
		// The records found here may never have been flushed: whoever wrote
		// them could have died first. Under SyncAlways flush them now, so
		// that the first batch appended can vouch for everything before it.
		// Older segments were flushed when they were rotated out.
		if opts.Sync == SyncAlways {
			if err := f.Sync(); err != nil {
				f.Close()
				return nil, fmt.Errorf("wal: sync %s: %w", tail.path, err)
			}
			l.settled = true
		}
	}

	l.synced = l.count // under SyncAlways flushed above; otherwise unused
	if opts.Sync == SyncInterval {
		l.stop = make(chan struct{})
		l.done = make(chan struct{})
		go l.syncLoop()
	}
	return l, nil
}

// Empty reports whether the log in dir holds no records, without opening it:
// either there is no log there, or its segments hold nothing beyond their
// headers. It judges by file names and sizes alone, so a log whose only
// content is an interrupted first write counts as not empty until it has been
// opened once. A log that starts after record 0 had records, even if all that
// is left of it is an empty segment.
func Empty(dir string) bool {
	files, err := segmentFiles(dir)
	if err != nil {
		return true
	}
	for _, sf := range files {
		if sf.first > 0 {
			return false
		}
		if info, err := os.Stat(filepath.Join(dir, sf.name)); err == nil && info.Size() > headerSize {
			return false
		}
	}
	return true
}

type segmentFile struct {
	name  string
	first uint64
}

// closedSegment describes a segment that is not the last one without reading
// its records. next is the first index of the segment after it.
func closedSegment(path string, first, next uint64) (*segment, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("wal: open %s: %w", path, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("wal: stat %s: %w", path, err)
	}
	if err := checkHeader(f, path, info.Size()); err != nil {
		return nil, err
	}
	// The count comes from the next segment's name. Every record takes at
	// least minFrameSize bytes, so the file's size bounds how many it can
	// hold; a count beyond that means a misnamed or missing segment, and is
	// refused before it can become the log's length.
	count := next - first
	if most := uint64(info.Size()-headerSize) / minFrameSize; count > most {
		return nil, fmt.Errorf("%w: %s: the next segment's name says this one holds %d records, but at %d bytes it can hold at most %d (is a segment missing or misnamed?)",
			ErrCorrupt, path, count, info.Size(), most)
	}
	return &segment{path: path, first: first, count: count, size: info.Size()}, nil
}

// segmentFiles lists the segment files in dir in log order. Files that are
// not segments, such as quarantined tails, are ignored.
func segmentFiles(dir string) ([]segmentFile, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("wal: list %s: %w", dir, err)
	}
	var out []segmentFile
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, segmentSuffix) {
			continue
		}
		first, err := strconv.ParseUint(strings.TrimSuffix(name, segmentSuffix), 10, 64)
		if err != nil {
			continue
		}
		out = append(out, segmentFile{name: name, first: first})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].first < out[j].first })
	return out, nil
}

// loadSegment validates one segment file and indexes its records. When last is
// true, a write that a crash interrupted is cut off, and the number of bytes
// removed is returned.
func loadSegment(path string, first uint64, last bool) (*segment, int64, error) {
	flag := os.O_RDONLY
	if last {
		flag = os.O_RDWR // recovery may need to truncate
	}
	f, err := os.OpenFile(path, flag, 0)
	if err != nil {
		return nil, 0, fmt.Errorf("wal: open %s: %w", path, err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, 0, fmt.Errorf("wal: stat %s: %w", path, err)
	}
	size := info.Size()
	seg := &segment{path: path, first: first, eager: true, loaded: true}

	// reset rewrites a clean header into a last segment that holds no
	// records because the process died while creating it.
	reset := func() (*segment, int64, error) {
		if err := f.Truncate(0); err != nil {
			return nil, 0, fmt.Errorf("wal: reset %s: %w", path, err)
		}
		if _, err := f.WriteAt([]byte(magic), 0); err != nil {
			return nil, 0, fmt.Errorf("wal: reset %s: %w", path, err)
		}
		if err := f.Sync(); err != nil {
			return nil, 0, fmt.Errorf("wal: sync %s: %w", path, err)
		}
		seg.size = headerSize
		seg.offsets = []int64{}
		return seg, size, nil
	}

	if size < headerSize {
		if !last {
			return nil, 0, fmt.Errorf("%w: %s: incomplete header", ErrCorrupt, path)
		}
		return reset()
	}
	header := make([]byte, headerSize)
	if _, err := f.ReadAt(header, 0); err != nil {
		return nil, 0, fmt.Errorf("wal: read %s: %w", path, err)
	}
	if string(header) != magic {
		if last {
			// A filesystem can keep a new file's length but not its bytes.
			// A blank file holds no records, so this too is a segment whose
			// creation was interrupted.
			blank, err := allZero(f, size)
			if err != nil {
				return nil, 0, fmt.Errorf("wal: read %s: %w", path, err)
			}
			if blank {
				return reset()
			}
		}
		return nil, 0, fmt.Errorf("%w: %s: unrecognized header (not a Holdfast log, or a newer format)", ErrCorrupt, path)
	}

	end, damage, err := scanFrames(f, headerSize, size, func(off int64, _ uint32) {
		seg.offsets = append(seg.offsets, off)
	})
	if err != nil {
		return nil, 0, fmt.Errorf("wal: read %s: %w", path, err)
	}
	seg.size = end
	seg.count = uint64(len(seg.offsets))
	if damage == "" {
		return seg, 0, nil
	}
	index := first + uint64(len(seg.offsets))
	if !last {
		// Older segments were flushed in full before the next one was
		// started, so damage in them is never an interrupted write.
		return nil, 0, fmt.Errorf("%w: %s: record %d at offset %d: %s", ErrCorrupt, path, index, end, damage)
	}

	// Damage in the last segment. An interrupted write is the usual cause and
	// is safe to cut off, but only if nothing after it was written on top of
	// a flushed log: that would mean the damaged bytes were once intact and
	// safe, and that cutting here would throw away stored records.
	proof, err := durableFrameAfter(f, end, size)
	switch {
	case errors.Is(err, errUndecided):
		return nil, 0, fmt.Errorf("%w: %s: record %d at offset %d: %s. The search for intact records after it was given up, "+
			"so this cannot be shown to be an interrupted write, and nothing was changed. Restore the file from a backup. "+
			"To keep only the %d records before the damage in this file, truncate it to %d bytes.",
			ErrCorrupt, path, index, end, damage, len(seg.offsets), end)
	case err != nil:
		return nil, 0, fmt.Errorf("wal: read %s: %w", path, err)
	case proof >= 0:
		return nil, 0, fmt.Errorf("%w: %s: record %d at offset %d: %s. The record at offset %d was written after everything before it "+
			"had been flushed to disk, so this is damage to stored data and not an interrupted write. Nothing was changed. "+
			"Restore the file from a backup. To keep only the %d records before the damage in this file and discard the rest, "+
			"truncate it to %d bytes.",
			ErrCorrupt, path, index, end, damage, proof, len(seg.offsets), end)
	}

	// An interrupted write. Set aside what is about to be cut, so that
	// recovery never destroys bytes without a trace, then truncate to the
	// last intact record.
	dropped := size - end
	if err := quarantine(f, path, end, dropped); err != nil {
		return nil, 0, fmt.Errorf("wal: %s ends in an incomplete write, but those %d bytes could not be set aside (%w); nothing was changed",
			path, dropped, err)
	}
	if err := f.Truncate(end); err != nil {
		return nil, 0, fmt.Errorf("wal: truncate %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return nil, 0, fmt.Errorf("wal: sync %s: %w", path, err)
	}
	return seg, dropped, nil
}

// scanFrames walks the frames in [from, size) of r and calls visit for each
// intact one. It returns the offset of the first frame that is not intact
// (size if they all are) and what is wrong with it. A non-nil error is a
// failed read, which says nothing about the data and must never be taken for
// damage.
func scanFrames(r io.ReaderAt, from, size int64, visit func(off int64, kind uint32)) (end int64, damage string, err error) {
	br := bufio.NewReaderSize(io.NewSectionReader(r, from, size-from), 1<<20)
	off := from
	var fh [frameHeaderSize]byte
	var buf []byte
	for off < size {
		if size-off < frameHeaderSize {
			return off, "incomplete frame header", nil
		}
		if _, err := io.ReadFull(br, fh[:]); err != nil {
			return off, "", fmt.Errorf("at offset %d: %w", off, err)
		}
		n, kind, problem := parseLength(binary.LittleEndian.Uint32(fh[0:4]), size-off-frameHeaderSize)
		if problem != "" {
			return off, problem, nil
		}
		if int64(cap(buf)) < n {
			buf = make([]byte, n)
		}
		buf = buf[:n]
		if _, err := io.ReadFull(br, buf); err != nil {
			return off, "", fmt.Errorf("at offset %d: %w", off, err)
		}
		if crc32.Checksum(buf, castagnoli) != binary.LittleEndian.Uint32(fh[4:8]) {
			return off, "checksum mismatch", nil
		}
		visit(off, kind)
		off += frameHeaderSize + n
	}
	return off, "", nil
}

// AfterDrop, if set, is called after DropBefore has deleted each segment.
// Tests use it to capture what a crash at that point would leave behind.
var AfterDrop func(path string)

// errUndecided reports that the search for intact frames was given up.
var errUndecided = errors.New("wal: search limit reached")

// resyncBudget bounds the checksum work spent looking for frames in a damaged
// region, in bytes. The search costs little unless the region is megabytes of
// random data, which an interrupted write does not leave behind. A variable
// so that tests can lower it.
var resyncBudget int64 = 8 << 30

// durableFrameAfter looks for proof that the frame at offset damaged was not
// torn by a crash: an intact frame further on, written as the first of a
// batch at a time when everything before it was already flushed. It returns
// that frame's offset, or -1 if there is none.
//
// Intact frames that prove nothing are expected after a real interrupted
// write: the rest of the batch that was being written, and, when the log is
// not flushed on every write, whole later batches.
func durableFrameAfter(r io.ReaderAt, damaged, size int64) (int64, error) {
	budget := resyncBudget
	for p := damaged + 1; p+frameHeaderSize <= size; {
		start, err := nextFrame(r, p, size, &budget)
		if err != nil {
			return -1, err
		}
		if start < 0 {
			return -1, nil // nothing after the damage parses as a frame
		}
		proof := int64(-1)
		stop, _, err := scanFrames(r, start, size, func(off int64, kind uint32) {
			if kind == kindDurable && proof < 0 {
				proof = off
			}
		})
		if err != nil {
			return -1, err
		}
		if proof >= 0 {
			return proof, nil
		}
		p = stop + 1 // either the end, or more damage to search past
	}
	return -1, nil
}

// nextFrame finds the first offset at or after p where an intact frame that
// starts a batch begins. Frame boundaries are unknown inside a damaged
// region, so every offset is tried: a word that parses as a length and is
// followed by a payload with the matching checksum is a frame. Continuation
// frames are skipped; they prove nothing, and their kind is the only one
// whose length word can occur inside UTF-8 text.
func nextFrame(r io.ReaderAt, p, size int64, budget *int64) (int64, error) {
	buf := make([]byte, 256<<10)
	for p+frameHeaderSize <= size {
		want := min(int64(len(buf)), size-p)
		if _, err := r.ReadAt(buf[:want], p); err != nil && !(errors.Is(err, io.EOF) && p+want == size) {
			return -1, fmt.Errorf("at offset %d: %w", p, err)
		}
		limit := want - frameHeaderSize // last position with a whole header in the buffer
		for i := int64(0); i <= limit; i++ {
			n, kind, problem := parseLength(binary.LittleEndian.Uint32(buf[i:]), size-(p+i)-frameHeaderSize)
			if problem != "" || kind == kindCont {
				continue
			}
			if *budget < n {
				return -1, errUndecided
			}
			*budget -= n
			ok, err := checksumMatches(r, p+i+frameHeaderSize, n, binary.LittleEndian.Uint32(buf[i+4:]))
			if err != nil {
				return -1, err
			}
			if ok {
				return p + i, nil
			}
		}
		p += limit + 1
	}
	return -1, nil
}

// checksumMatches reports whether the n bytes at off have the given checksum.
func checksumMatches(r io.ReaderAt, off, n int64, want uint32) (bool, error) {
	var sum uint32
	buf := make([]byte, min(n, 1<<20))
	for n > 0 {
		chunk := buf[:min(n, int64(len(buf)))]
		if _, err := r.ReadAt(chunk, off); err != nil && !errors.Is(err, io.EOF) {
			return false, fmt.Errorf("at offset %d: %w", off, err)
		}
		sum = crc32.Update(sum, castagnoli, chunk)
		off += int64(len(chunk))
		n -= int64(len(chunk))
	}
	return sum == want, nil
}

// allZero reports whether the first size bytes of r are all zero.
func allZero(r io.ReaderAt, size int64) (bool, error) {
	buf := make([]byte, 64<<10)
	for off := int64(0); off < size; {
		chunk := buf[:min(size-off, int64(len(buf)))]
		if _, err := r.ReadAt(chunk, off); err != nil && !errors.Is(err, io.EOF) {
			return false, err
		}
		for _, b := range chunk {
			if b != 0 {
				return false, nil
			}
		}
		off += int64(len(chunk))
	}
	return true, nil
}

// quarantine copies n bytes starting at off into a sibling file and flushes
// it. The caller truncates only if this succeeds: the bytes are almost always
// a write nobody was told had succeeded, but "almost always" is not a reason
// to make them unrecoverable.
func quarantine(f *os.File, path string, off, n int64) error {
	dst, err := os.OpenFile(fmt.Sprintf("%s.torn-%d", path, time.Now().UnixNano()),
		os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = io.Copy(dst, io.NewSectionReader(f, off, n))
	if err == nil {
		err = dst.Sync()
	}
	if cerr := dst.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst.Name())
		return err
	}
	return syncDir(filepath.Dir(path))
}

// addSegment creates a new, empty segment starting at the current record
// count and makes it the append target. The caller holds l.mu, or is Open.
func (l *Log) addSegment() error {
	path := filepath.Join(l.dir, fmt.Sprintf("%020d%s", l.count, segmentSuffix))
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("wal: create %s: %w", path, err)
	}
	if _, err := f.Write([]byte(magic)); err != nil {
		f.Close()
		return fmt.Errorf("wal: write header %s: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return fmt.Errorf("wal: sync %s: %w", path, err)
	}
	// The new directory entry must be durable too, or the segment could
	// vanish after a crash.
	if err := syncDir(l.dir); err != nil {
		f.Close()
		return err
	}
	l.segments = append(l.segments, &segment{path: path, first: l.count, size: headerSize, offsets: []int64{}, eager: true, loaded: true})
	l.active = f
	l.bytes += headerSize
	return nil
}

// syncDir fsyncs a directory so that entries created in it survive a crash.
func syncDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil // directories cannot be fsynced on Windows
	}
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("wal: open %s: %w", dir, err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("wal: sync %s: %w", dir, err)
	}
	return nil
}

// Append writes the payloads as consecutive records and returns the index of
// the first one once they are written and, under SyncAlways, flushed. It is
// Enqueue followed by SyncTo.
func (l *Log) Append(payloads ...[]byte) (uint64, error) {
	first, err := l.Enqueue(payloads...)
	if err != nil {
		return 0, err
	}
	return first, l.SyncTo(first + uint64(len(payloads)))
}

// Enqueue accepts the payloads as the next consecutive records and returns
// the index of the first one. Under SyncInterval and SyncNever they are
// written before it returns. Under SyncAlways they are queued, and the next
// SyncTo writes everything queued with one write call and flushes it with one
// fsync: that is group commit. Records are not durable until SyncTo covering
// them has returned nil. The caller must not modify the payloads afterwards.
func (l *Log) Enqueue(payloads ...[]byte) (uint64, error) {
	total := 0
	for _, p := range payloads {
		switch {
		case len(p) == 0:
			return 0, ErrEmpty
		case len(p) > MaxRecordSize:
			return 0, ErrTooLarge
		}
		total += frameHeaderSize + len(p)
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, ErrClosed
	}
	if l.failed != nil {
		return 0, fmt.Errorf("%w: %v", ErrFailed, l.failed)
	}
	first := l.count + l.queued
	if len(payloads) == 0 {
		return first, nil
	}
	if uint64(len(payloads)) > maxIndex-first {
		return 0, ErrLogFull
	}
	b := pendingBatch{payloads: payloads, total: total}
	if l.opts.Sync != SyncAlways {
		if err := l.writeLocked(b); err != nil {
			return 0, err
		}
		return first, nil
	}
	l.pending = append(l.pending, b)
	l.queued += uint64(len(payloads))
	return first, nil
}

// beforeGroupSync, when set by a test, runs before each group fsync, outside
// the lock.
var beforeGroupSync func()

// pendingBatch is a batch accepted by Enqueue and not yet written.
type pendingBatch struct {
	payloads [][]byte
	total    int // bytes the batch takes in the file, frame headers included
}

// SyncTo returns once every record with an index below upto is on stable
// storage. Under SyncInterval and SyncNever it returns at once.
//
// Callers that arrive while a flush is in progress wait for it, and the first
// of them to find the log idle becomes the leader: it writes out everything
// queued by then and fsyncs once for all of them. A batch written by a leader
// is written only after the previous flush has finished, so the first frame
// of every group can vouch for everything before it (see the durability
// contract above): what recovery cannot tell from a torn write is at most the
// last group, as before group commit it was the last batch.
func (l *Log) SyncTo(upto uint64) error {
	if l.opts.Sync != SyncAlways {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	for {
		if l.synced >= upto {
			return nil
		}
		if l.failed != nil {
			return fmt.Errorf("%w: %v", ErrFailed, l.failed)
		}
		if l.closed {
			return ErrClosed
		}
		if !l.flushing {
			break
		}
		l.idle.Wait()
	}
	return l.flushLocked()
}

// flushLocked writes out what is queued and fsyncs the active segment. The
// caller holds l.mu and no flush is in progress. The lock is released during
// the fsync so that Enqueue keeps accepting the next group meanwhile; nothing
// else writes to, rotates or closes the file until flushing is cleared.
func (l *Log) flushLocked() error {
	l.flushing = true
	defer func() {
		l.flushing = false
		l.idle.Broadcast()
	}()
	if err := l.writePendingLocked(); err != nil {
		return err
	}
	if !l.dirty {
		l.synced = l.count
		return nil
	}
	f, target := l.active, l.count
	l.mu.Unlock()
	if beforeGroupSync != nil {
		beforeGroupSync()
	}
	err := f.Sync()
	l.mu.Lock()
	if err != nil {
		// After a failed fsync the kernel may have dropped the dirty pages,
		// so retrying would report success for data that is gone.
		if l.failed == nil {
			l.failed = err
		}
		return fmt.Errorf("wal: sync: %w", err)
	}
	l.synced = max(l.synced, target)
	if l.count == target { // nothing was written while the lock was released
		l.dirty = false
		l.settled = true
	}
	return nil
}

// waitingLeader reports whether a flush is in progress. For tests.
func (l *Log) waitingLeader() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.flushing
}

// quiesceLocked waits until no flush is in progress and writes out what is
// queued, so that the file holds every accepted record. Readers of the file
// and anything that rotates or closes it call it first. The caller holds l.mu.
func (l *Log) quiesceLocked() error {
	for l.flushing {
		l.idle.Wait()
	}
	if l.closed {
		return ErrClosed
	}
	return l.writePendingLocked()
}

// writePendingLocked writes the queued batches to the file, in order.
func (l *Log) writePendingLocked() error {
	if l.failed != nil {
		if len(l.pending) > 0 {
			return fmt.Errorf("%w: %v", ErrFailed, l.failed)
		}
		return nil
	}
	for len(l.pending) > 0 {
		b := l.pending[0]
		if err := l.writeLocked(b); err != nil {
			l.pending, l.queued = nil, 0
			return err
		}
		l.pending[0] = pendingBatch{}
		l.pending = l.pending[1:]
		l.queued -= uint64(len(b.payloads))
	}
	l.pending = nil
	return nil
}

// writeLocked writes one batch with a single write call, without flushing
// it. The caller holds l.mu and no flush is in progress.
func (l *Log) writeLocked(b pendingBatch) error {
	seg := l.segments[len(l.segments)-1]
	if seg.size >= l.opts.SegmentSize && seg.count > 0 {
		if err := l.rotate(); err != nil {
			l.failed = err
			return err
		}
		seg = l.segments[len(l.segments)-1]
	}

	// The first frame of the batch records whether everything already in the
	// log is known to be flushed. Recovery relies on that being true whenever
	// it says so, and on nothing else.
	kind := kindFirst
	if l.settled {
		kind = kindDurable
	}
	buf := make([]byte, 0, b.total)
	offsets := make([]int64, len(b.payloads))
	off := seg.size
	for i, p := range b.payloads {
		offsets[i] = off
		var fh [frameHeaderSize]byte
		binary.LittleEndian.PutUint32(fh[0:4], uint32(len(p))|kind<<kindShift)
		binary.LittleEndian.PutUint32(fh[4:8], crc32.Checksum(p, castagnoli))
		buf = append(buf, fh[:]...)
		buf = append(buf, p...)
		off += frameHeaderSize + int64(len(p))
		kind = kindCont
	}

	if _, err := l.active.Write(buf); err != nil {
		// Some bytes may have reached the file. Cut them off if possible and
		// stop accepting writes either way.
		_ = l.active.Truncate(seg.size)
		l.failed = err
		return fmt.Errorf("wal: append: %w", err)
	}
	l.dirty = true
	l.settled = false

	seg.offsets = append(seg.offsets, offsets...)
	seg.count += uint64(len(b.payloads))
	seg.size = off
	l.count += uint64(len(b.payloads))
	l.bytes += int64(b.total)
	return nil
}

// rotate makes the current segment durable, closes it and starts a new one.
// The caller holds l.mu.
func (l *Log) rotate() error {
	if err := l.active.Sync(); err != nil {
		return fmt.Errorf("wal: sync before rotation: %w", err)
	}
	if err := l.active.Close(); err != nil {
		return fmt.Errorf("wal: close before rotation: %w", err)
	}
	l.dirty = false
	if err := l.addSegment(); err != nil {
		return err
	}
	l.settled = true // the old segment and the new header are both flushed
	l.synced = l.count
	return nil
}

// Rotate closes the current segment and starts a new one, so that the next
// record begins a segment. It does nothing if the current segment holds no
// records. Callers use it to line segment boundaries up with points they
// may later want to drop the log before (see DropBefore).
func (l *Log) Rotate() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return ErrClosed
	}
	if err := l.quiesceLocked(); err != nil {
		return err
	}
	if l.failed != nil {
		return fmt.Errorf("%w: %v", ErrFailed, l.failed)
	}
	if l.segments[len(l.segments)-1].count == 0 {
		return nil
	}
	if err := l.rotate(); err != nil {
		l.failed = err
		return err
	}
	return nil
}

// First returns the index of the first record the log holds: 0, unless
// DropBefore has removed segments from the front.
func (l *Log) First() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.segments[0].first
}

// DropBefore deletes every segment whose records all have indexes below
// index, and returns how many it deleted and their size in bytes. The
// segment being appended to is never deleted, and no segment is ever
// rewritten by it: only whole files go. They are deleted oldest first, each
// followed by a flush of the directory, so that a crash at any point leaves a
// log that is a contiguous run of segments.
//
// The caller is responsible for knowing that the records are no longer
// needed. Records below index that share a segment with later ones stay.
func (l *Log) DropBefore(index uint64) (segments int, bytes int64, err error) {
	l.maint.Lock()
	defer l.maint.Unlock()
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return 0, 0, ErrClosed
	}
	var doomed []*segment
	for len(l.segments) > 1 {
		s := l.segments[0]
		if s.first+s.count > index {
			break
		}
		doomed = append(doomed, s)
		l.segments = l.segments[1:]
		l.bytes -= s.size
	}
	l.mu.Unlock()

	// Readers that listed a doomed segment before it was taken off the list
	// either have it open already (and keep reading it) or find it gone and
	// report ErrCompacted.
	for _, s := range doomed {
		if err := os.Remove(s.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return segments, bytes, fmt.Errorf("wal: remove %s: %w", s.path, err)
		}
		if err := syncDir(l.dir); err != nil {
			return segments, bytes, err
		}
		segments++
		bytes += s.size
		if AfterDrop != nil {
			AfterDrop(s.path)
		}
	}
	return segments, bytes, nil
}

// Frame returns the checksum and file offset of the record at index, after
// checking that the record is intact. hint is the record's offset if the
// caller knows it (pass -1 otherwise); it saves loading a closed segment that
// has not been read yet. A hint that does not point at an intact frame is
// reported as ErrCorrupt.
func (l *Log) Frame(index uint64, hint int64) (crc uint32, offset int64, err error) {
	l.rmu.RLock()
	defer l.rmu.RUnlock()
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return 0, 0, ErrClosed
	}
	if l.queued > 0 && index >= l.count {
		if err := l.quiesceLocked(); err != nil {
			l.mu.Unlock()
			return 0, 0, err
		}
	}
	var seg *segment
	for _, s := range l.segments {
		if index >= s.first && index < s.first+s.count {
			seg = s
			break
		}
	}
	if seg == nil {
		first := l.segments[0].first
		l.mu.Unlock()
		if index < first {
			return 0, 0, ErrCompacted
		}
		return 0, 0, fmt.Errorf("wal: no record %d", index)
	}
	offset = hint
	if seg.eager {
		offset = seg.offsets[index-seg.first]
	}
	path := seg.path
	l.mu.Unlock()
	if offset < headerSize {
		if err := seg.load(); err != nil {
			return 0, 0, err
		}
		offset = seg.offsets[index-seg.first]
	}

	f, err := os.Open(path)
	if err != nil {
		return 0, 0, fmt.Errorf("wal: open %s: %w", path, err)
	}
	defer f.Close()
	var fh [frameHeaderSize]byte
	if _, err := f.ReadAt(fh[:], offset); err != nil {
		return 0, 0, readFailure(path, index, err)
	}
	n, _, problem := parseLength(binary.LittleEndian.Uint32(fh[0:4]), MaxRecordSize)
	if problem != "" {
		return 0, 0, fmt.Errorf("%w: %s: record %d at offset %d: %s", ErrCorrupt, path, index, offset, problem)
	}
	crc = binary.LittleEndian.Uint32(fh[4:8])
	ok, err := checksumMatches(f, offset+frameHeaderSize, n, crc)
	if err != nil {
		return 0, 0, err
	}
	if !ok {
		return 0, 0, fmt.Errorf("%w: %s: record %d at offset %d: checksum mismatch", ErrCorrupt, path, index, offset)
	}
	return crc, offset, nil
}

// Read calls fn for up to max records starting at index from, in order. The
// payload passed to fn is only valid during the call. If fn returns ErrStop,
// Read stops and returns nil; any other error is returned as is.
//
// Read sees every record that was appended before it was called and may run
// concurrently with Append.
func (l *Log) Read(from uint64, max int, fn func(index uint64, payload []byte) error) error {
	if max <= 0 {
		return nil
	}
	l.rmu.RLock()
	defer l.rmu.RUnlock()

	type span struct {
		path   string
		lo, hi int64  // byte range to read
		first  uint64 // index of the first record in the range
		n      int    // records in the range
	}

	// First find the segments the range touches, then load any of them that
	// have not been read yet, without holding the lock: that is a scan of a
	// whole file, and appends should not wait for it.
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return ErrClosed
	}
	// Queued records are part of the log: write them out so they can be read.
	if l.queued > 0 {
		if err := l.quiesceLocked(); err != nil {
			l.mu.Unlock()
			return err
		}
	}
	if from < l.segments[0].first {
		l.mu.Unlock()
		return ErrCompacted
	}
	end := l.count
	if remaining := l.count - min(from, l.count); uint64(max) < remaining {
		end = from + uint64(max)
	}
	var touched []*segment
	for _, s := range l.segments {
		if s.first+s.count > from && s.first < end {
			touched = append(touched, s)
		}
	}
	l.mu.Unlock()
	for _, s := range touched {
		if err := s.load(); err != nil {
			if errors.Is(err, ErrCorrupt) && l.First() > s.first {
				return ErrCompacted // deleted by DropBefore while we looked
			}
			return err
		}
	}

	l.mu.Lock()
	var spans []span
	for _, s := range touched {
		segEnd := s.first + s.count
		lo := max64(from, s.first)
		hi := min(end, segEnd)
		sp := span{path: s.path, first: lo, n: int(hi - lo), lo: s.offsets[lo-s.first], hi: s.size}
		if hi < segEnd {
			sp.hi = s.offsets[hi-s.first]
		}
		spans = append(spans, sp)
	}
	l.mu.Unlock()

	var buf []byte
	for _, sp := range spans {
		f, err := os.Open(sp.path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && l.First() > sp.first {
				return ErrCompacted // deleted by DropBefore while we read
			}
			return fmt.Errorf("wal: open %s: %w", sp.path, err)
		}
		r := bufio.NewReaderSize(io.NewSectionReader(f, sp.lo, sp.hi-sp.lo), 1<<20)
		for i := 0; i < sp.n; i++ {
			var fh [frameHeaderSize]byte
			if _, err := io.ReadFull(r, fh[:]); err != nil {
				f.Close()
				return readFailure(sp.path, sp.first+uint64(i), err)
			}
			n64, _, problem := parseLength(binary.LittleEndian.Uint32(fh[0:4]), MaxRecordSize)
			sum := binary.LittleEndian.Uint32(fh[4:8])
			if problem != "" {
				f.Close()
				return fmt.Errorf("%w: %s: record %d: %s", ErrCorrupt, sp.path, sp.first+uint64(i), problem)
			}
			n := int(n64)
			if cap(buf) < n {
				buf = make([]byte, n)
			}
			buf = buf[:n]
			if _, err := io.ReadFull(r, buf); err != nil {
				f.Close()
				return readFailure(sp.path, sp.first+uint64(i), err)
			}
			if crc32.Checksum(buf, castagnoli) != sum {
				f.Close()
				return fmt.Errorf("%w: %s: record %d: checksum mismatch", ErrCorrupt, sp.path, sp.first+uint64(i))
			}
			if err := fn(sp.first+uint64(i), buf); err != nil {
				f.Close()
				if errors.Is(err, ErrStop) {
					return nil
				}
				return err
			}
		}
		f.Close()
	}
	return nil
}

// readFailure describes a record that could not be read back. A file that
// ends early has lost data and is reported as damage; anything else is the
// storage failing to answer, which says nothing about what is stored.
func readFailure(path string, index uint64, err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return fmt.Errorf("%w: %s: record %d: the file is shorter than when it was written", ErrCorrupt, path, index)
	}
	return fmt.Errorf("wal: read %s: record %d: %w", path, index, err)
}

func max64(a, b uint64) uint64 {
	if a > b {
		return a
	}
	return b
}

// Len returns the number of records in the log.
func (l *Log) Len() uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.count + l.queued
}

// Size returns the bytes of valid data on disk, segment headers included.
func (l *Log) Size() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bytes
}

// Segments returns the number of segment files.
func (l *Log) Segments() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.segments)
}

// Dropped returns how many bytes of a torn tail were cut off when the log was
// opened. Zero means the previous shutdown was clean.
func (l *Log) Dropped() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.dropped
}

// Sync writes out queued records and flushes everything to stable storage.
func (l *Log) Sync() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.syncLocked()
}

func (l *Log) syncLocked() error {
	if l.closed {
		return ErrClosed
	}
	if err := l.quiesceLocked(); err != nil {
		return err
	}
	if l.failed != nil {
		return fmt.Errorf("%w: %v", ErrFailed, l.failed)
	}
	if !l.dirty {
		return nil
	}
	if err := l.active.Sync(); err != nil {
		l.failed = err
		return fmt.Errorf("wal: sync: %w", err)
	}
	l.dirty = false
	l.settled = true
	l.synced = l.count
	return nil
}

// syncLoop is the background syncer used under SyncInterval.
func (l *Log) syncLoop() {
	defer close(l.done)
	ticker := time.NewTicker(l.opts.SyncInterval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			l.mu.Lock()
			if !l.closed && l.failed == nil {
				_ = l.syncLocked() // a failure is recorded in l.failed
			}
			l.mu.Unlock()
		}
	}
}

// Close flushes and closes the log. It is safe to call more than once.
func (l *Log) Close() error {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return nil
	}
	err := l.quiesceLocked() // waits for a leader; queued records are written
	if l.failed == nil && l.dirty {
		if err = l.active.Sync(); err == nil {
			l.synced = l.count
		}
	}
	if cerr := l.active.Close(); err == nil {
		err = cerr
	}
	l.closed = true
	stop := l.stop
	l.mu.Unlock()

	if stop != nil {
		close(stop)
		<-l.done
	}
	if err != nil {
		return fmt.Errorf("wal: close: %w", err)
	}
	return nil
}
