package wal

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func record(i int) []byte { return []byte(fmt.Sprintf("record-%04d", i)) }

func mustOpen(t *testing.T, dir string, opts Options) *Log {
	t.Helper()
	l, err := Open(dir, opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { l.Close() })
	return l
}

func appendN(t *testing.T, l *Log, from, n int) {
	t.Helper()
	for i := from; i < from+n; i++ {
		idx, err := l.Append(record(i))
		if err != nil {
			t.Fatalf("Append(%d): %v", i, err)
		}
		if idx != uint64(i) {
			t.Fatalf("Append(%d) returned index %d", i, idx)
		}
	}
}

// readAll returns every record in the log and checks the indexes are dense.
func readAll(t *testing.T, l *Log) [][]byte {
	t.Helper()
	var out [][]byte
	err := l.Read(0, int(l.Len()), func(i uint64, p []byte) error {
		if i != uint64(len(out)) {
			return fmt.Errorf("got index %d, want %d", i, len(out))
		}
		out = append(out, bytes.Clone(p))
		return nil
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	return out
}

func checkRecords(t *testing.T, got [][]byte, n int) {
	t.Helper()
	if len(got) != n {
		t.Fatalf("got %d records, want %d", len(got), n)
	}
	for i, p := range got {
		if !bytes.Equal(p, record(i)) {
			t.Fatalf("record %d = %q, want %q", i, p, record(i))
		}
	}
}

func lastSegment(t *testing.T, dir string) string {
	t.Helper()
	files, err := segmentFiles(dir)
	if err != nil || len(files) == 0 {
		t.Fatalf("segmentFiles: %v (found %d)", err, len(files))
	}
	return filepath.Join(dir, files[len(files)-1].name)
}

func TestAppendReadReopen(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{})
	appendN(t, l, 0, 25)
	checkRecords(t, readAll(t, l), 25)
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	l = mustOpen(t, dir, Options{})
	if l.Dropped() != 0 {
		t.Fatalf("clean reopen dropped %d bytes", l.Dropped())
	}
	checkRecords(t, readAll(t, l), 25)
	appendN(t, l, 25, 5)
	checkRecords(t, readAll(t, l), 30)
}

func TestBatchAppend(t *testing.T) {
	l := mustOpen(t, t.TempDir(), Options{})
	appendN(t, l, 0, 2)
	first, err := l.Append(record(2), record(3), record(4))
	if err != nil {
		t.Fatalf("Append batch: %v", err)
	}
	if first != 2 {
		t.Fatalf("batch started at index %d, want 2", first)
	}
	checkRecords(t, readAll(t, l), 5)
}

func TestRotationAcrossSegments(t *testing.T) {
	dir := t.TempDir()
	opts := Options{SegmentSize: 128} // a few records per segment
	l := mustOpen(t, dir, opts)
	appendN(t, l, 0, 100)
	if l.Segments() < 5 {
		t.Fatalf("expected several segments, got %d", l.Segments())
	}
	checkRecords(t, readAll(t, l), 100)
	l.Close()

	l = mustOpen(t, dir, opts)
	checkRecords(t, readAll(t, l), 100)

	// A range that starts and ends in the middle of different segments.
	var got []uint64
	if err := l.Read(37, 21, func(i uint64, p []byte) error {
		if !bytes.Equal(p, record(int(i))) {
			return fmt.Errorf("record %d = %q", i, p)
		}
		got = append(got, i)
		return nil
	}); err != nil {
		t.Fatalf("Read range: %v", err)
	}
	if len(got) != 21 || got[0] != 37 || got[20] != 57 {
		t.Fatalf("range read returned %v", got)
	}
}

func TestReadStopsEarly(t *testing.T) {
	l := mustOpen(t, t.TempDir(), Options{})
	appendN(t, l, 0, 10)
	seen := 0
	err := l.Read(0, 10, func(i uint64, _ []byte) error {
		seen++
		if i == 3 {
			return ErrStop
		}
		return nil
	})
	if err != nil {
		t.Fatalf("Read: %v", err)
	}
	if seen != 4 {
		t.Fatalf("callback ran %d times, want 4", seen)
	}

	// Reading past the end is not an error.
	if err := l.Read(10, 5, func(uint64, []byte) error { t.Fatal("unexpected record"); return nil }); err != nil {
		t.Fatalf("Read past end: %v", err)
	}
	if err := l.Read(99, 5, func(uint64, []byte) error { t.Fatal("unexpected record"); return nil }); err != nil {
		t.Fatalf("Read far past end: %v", err)
	}
}

// A crash in the middle of a write leaves a partial frame at the end of the
// file. Opening must keep every complete record, drop the partial one, and
// leave the log appendable.
func TestTornTailIsTruncated(t *testing.T) {
	for _, tc := range []struct {
		name   string
		damage func(t *testing.T, path string)
	}{
		{"partial payload", func(t *testing.T, path string) {
			info, _ := os.Stat(path)
			if err := os.Truncate(path, info.Size()-3); err != nil {
				t.Fatal(err)
			}
		}},
		{"partial frame header", func(t *testing.T, path string) {
			appendBytes(t, path, []byte{0x0b, 0x00, 0x00})
		}},
		{"garbage frame", func(t *testing.T, path string) {
			appendBytes(t, path, []byte{0x04, 0x00, 0x00, 0x00, 0xde, 0xad, 0xbe, 0xef, 'j', 'u', 'n', 'k'})
		}},
		{"absurd length", func(t *testing.T, path string) {
			appendBytes(t, path, []byte{0xff, 0xff, 0xff, 0x7f, 0, 0, 0, 0, 1, 2, 3})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			l := mustOpen(t, dir, Options{})
			appendN(t, l, 0, 10)
			l.Close()

			tc.damage(t, lastSegment(t, dir))

			l = mustOpen(t, dir, Options{})
			if l.Dropped() == 0 {
				t.Fatal("recovery reported no dropped bytes")
			}
			want := 10
			if tc.name == "partial payload" {
				want = 9 // the last record itself was cut
			}
			checkRecords(t, readAll(t, l), want)

			// The cut bytes are preserved next to the segment.
			matches, _ := filepath.Glob(filepath.Join(dir, "*.torn-*"))
			if len(matches) != 1 {
				t.Fatalf("expected one quarantined tail, found %v", matches)
			}

			// The log keeps working, and a second open is clean.
			appendN(t, l, want, 3)
			l.Close()
			l = mustOpen(t, dir, Options{})
			if l.Dropped() != 0 {
				t.Fatalf("second open dropped %d bytes", l.Dropped())
			}
			checkRecords(t, readAll(t, l), want+3)
		})
	}
}

// Filesystems can leave a zero-filled tail after a crash. Zeros must not be
// mistaken for empty records.
func TestZeroFilledTailIsNotRecords(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{})
	appendN(t, l, 0, 4)
	l.Close()

	appendBytes(t, lastSegment(t, dir), make([]byte, 4096))

	l = mustOpen(t, dir, Options{})
	checkRecords(t, readAll(t, l), 4)
	if l.Dropped() != 4096 {
		t.Fatalf("dropped %d bytes, want 4096", l.Dropped())
	}
}

// Damage in a segment that is not the last one cannot be a torn write, so it
// must be reported rather than repaired.
func TestCorruptionInOlderSegmentIsFatal(t *testing.T) {
	dir := t.TempDir()
	opts := Options{SegmentSize: 128}
	l := mustOpen(t, dir, opts)
	appendN(t, l, 0, 40)
	l.Close()

	files, _ := segmentFiles(dir)
	if len(files) < 3 {
		t.Fatalf("need at least 3 segments, have %d", len(files))
	}
	path := filepath.Join(dir, files[0].name)
	before, _ := os.ReadFile(path)
	damaged := bytes.Clone(before)
	damaged[len(damaged)-1] ^= 0xff
	if err := os.WriteFile(path, damaged, 0o644); err != nil {
		t.Fatal(err)
	}

	// Closed segments are checked when they are read, not when the log is
	// opened, so that opening costs no more than the last segment.
	l = mustOpen(t, dir, opts)
	if err := l.Read(0, 1000, func(uint64, []byte) error { return nil }); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Read error = %v, want ErrCorrupt", err)
	}
	// Records in later segments are still readable.
	if err := l.Read(files[1].first, 1, func(uint64, []byte) error { return nil }); err != nil {
		t.Fatalf("Read of a later segment: %v", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(after, damaged) {
		t.Fatal("the log modified a segment it reported as corrupt")
	}
}

func TestMissingSegmentIsFatal(t *testing.T) {
	dir := t.TempDir()
	opts := Options{SegmentSize: 128}
	l := mustOpen(t, dir, opts)
	appendN(t, l, 0, 40)
	l.Close()

	files, _ := segmentFiles(dir)
	if err := os.Remove(filepath.Join(dir, files[1].name)); err != nil {
		t.Fatal(err)
	}
	l = mustOpen(t, dir, opts)
	if err := l.Read(0, 1000, func(uint64, []byte) error { return nil }); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Read error = %v, want ErrCorrupt", err)
	}
}

// A closed segment whose header is wrong is refused at open: that much is
// checked without reading the records.
func TestBadHeaderInOlderSegmentIsFatal(t *testing.T) {
	dir := t.TempDir()
	opts := Options{SegmentSize: 128}
	l := mustOpen(t, dir, opts)
	appendN(t, l, 0, 40)
	l.Close()
	files, _ := segmentFiles(dir)
	path := filepath.Join(dir, files[0].name)
	b, _ := os.ReadFile(path)
	b[0] ^= 0xff
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, opts); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open error = %v, want ErrCorrupt", err)
	}
}

func TestDropBefore(t *testing.T) {
	dir := t.TempDir()
	opts := Options{SegmentSize: 1 << 20}
	l := mustOpen(t, dir, opts)
	appendN(t, l, 0, 10)
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	appendN(t, l, 10, 10)
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	if err := l.Rotate(); err != nil { // nothing to rotate: no empty segment is made
		t.Fatal(err)
	}
	appendN(t, l, 20, 5)
	if n := l.Segments(); n != 3 {
		t.Fatalf("%d segments, want 3", n)
	}

	// Index 15 is inside the second segment, so only the first can go.
	n, _, err := l.DropBefore(15)
	if err != nil || n != 1 {
		t.Fatalf("DropBefore(15) = %d, %v; want 1 segment", n, err)
	}
	if l.First() != 10 || l.Len() != 25 {
		t.Fatalf("First %d Len %d, want 10 and 25", l.First(), l.Len())
	}
	if err := l.Read(5, 10, func(uint64, []byte) error { return nil }); !errors.Is(err, ErrCompacted) {
		t.Fatalf("Read before the first record: %v, want ErrCompacted", err)
	}
	if _, _, err := l.Frame(3, -1); !errors.Is(err, ErrCompacted) {
		t.Fatalf("Frame before the first record: %v, want ErrCompacted", err)
	}
	// The live segment is never dropped, whatever the index.
	if n, _, err := l.DropBefore(1000); err != nil || n != 1 {
		t.Fatalf("DropBefore(1000) = %d, %v; want 1 segment", n, err)
	}
	if l.Segments() != 1 || l.First() != 20 {
		t.Fatalf("after dropping: %d segments, first %d", l.Segments(), l.First())
	}
	l.Close()

	// The log reopens where it now starts, and keeps its indexes.
	l = mustOpen(t, dir, opts)
	if l.First() != 20 || l.Len() != 25 {
		t.Fatalf("reopened: First %d Len %d", l.First(), l.Len())
	}
	var got []string
	if err := l.Read(20, 100, func(i uint64, p []byte) error {
		if string(p) != string(record(int(i))) {
			return fmt.Errorf("record %d = %q", i, p)
		}
		got = append(got, string(p))
		return nil
	}); err != nil || len(got) != 5 {
		t.Fatalf("Read: %v (%d records)", err, len(got))
	}
	if idx, err := l.Append(record(25)); err != nil || idx != 25 {
		t.Fatalf("Append after reopen = %d, %v", idx, err)
	}
}

func TestFrame(t *testing.T) {
	dir := t.TempDir()
	opts := Options{SegmentSize: 128}
	l := mustOpen(t, dir, opts)
	appendN(t, l, 0, 40)
	crc, off, err := l.Frame(2, -1)
	if err != nil {
		t.Fatal(err)
	}
	l.Close()

	l = mustOpen(t, dir, opts) // segment 0 is now closed and not yet read
	if c, o, err := l.Frame(2, off); err != nil || c != crc || o != off {
		t.Fatalf("Frame with hint = %x, %d, %v; want %x, %d", c, o, err, crc, off)
	}
	if c, _, err := l.Frame(2, -1); err != nil || c != crc {
		t.Fatalf("Frame without hint = %x, %v", c, err)
	}
	if _, _, err := l.Frame(2, off+1); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Frame with a wrong hint: %v, want ErrCorrupt", err)
	}
}

func TestUnknownHeaderIsRejected(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "00000000000000000000.wal"), []byte("NOTAWAL!payload"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, Options{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open error = %v, want ErrCorrupt", err)
	}
}

// A crash while creating a segment can leave a file shorter than its header.
func TestIncompleteNewSegmentIsReset(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "00000000000000000000.wal"), []byte("HFW"), 0o644); err != nil {
		t.Fatal(err)
	}
	l := mustOpen(t, dir, Options{})
	if l.Len() != 0 {
		t.Fatalf("Len = %d, want 0", l.Len())
	}
	appendN(t, l, 0, 3)
	l.Close()
	l = mustOpen(t, dir, Options{})
	checkRecords(t, readAll(t, l), 3)
}

func TestRejectsEmptyAndOversizedRecords(t *testing.T) {
	l := mustOpen(t, t.TempDir(), Options{})
	if _, err := l.Append([]byte{}); !errors.Is(err, ErrEmpty) {
		t.Fatalf("empty record: err = %v, want ErrEmpty", err)
	}
	if _, err := l.Append(make([]byte, MaxRecordSize+1)); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized record: err = %v, want ErrTooLarge", err)
	}
	// A rejected batch must not have written anything.
	if _, err := l.Append(record(0), nil); !errors.Is(err, ErrEmpty) {
		t.Fatalf("batch with empty record: err = %v, want ErrEmpty", err)
	}
	if l.Len() != 0 {
		t.Fatalf("Len = %d after rejected appends, want 0", l.Len())
	}
}

func TestClosedLog(t *testing.T) {
	l := mustOpen(t, t.TempDir(), Options{})
	appendN(t, l, 0, 1)
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := l.Append(record(1)); !errors.Is(err, ErrClosed) {
		t.Fatalf("Append after Close: err = %v, want ErrClosed", err)
	}
	if err := l.Read(0, 1, func(uint64, []byte) error { return nil }); !errors.Is(err, ErrClosed) {
		t.Fatalf("Read after Close: err = %v, want ErrClosed", err)
	}
}

func TestSyncPolicies(t *testing.T) {
	for _, policy := range []SyncPolicy{SyncAlways, SyncInterval, SyncNever} {
		t.Run(policy.String(), func(t *testing.T) {
			dir := t.TempDir()
			opts := Options{Sync: policy, SyncInterval: time.Millisecond}
			l := mustOpen(t, dir, opts)
			appendN(t, l, 0, 20)
			if policy == SyncInterval {
				time.Sleep(10 * time.Millisecond) // let the background syncer run
			}
			if err := l.Sync(); err != nil {
				t.Fatalf("Sync: %v", err)
			}
			if err := l.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			l = mustOpen(t, dir, opts)
			checkRecords(t, readAll(t, l), 20)
		})
	}
}

func TestParseSyncPolicy(t *testing.T) {
	for in, want := range map[string]SyncPolicy{"": SyncAlways, "always": SyncAlways, " Interval ": SyncInterval, "NEVER": SyncNever} {
		got, err := ParseSyncPolicy(in)
		if err != nil || got != want {
			t.Errorf("ParseSyncPolicy(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	if _, err := ParseSyncPolicy("sometimes"); err == nil || !strings.Contains(err.Error(), "sometimes") {
		t.Errorf("ParseSyncPolicy(sometimes) error = %v", err)
	}
}

// Readers must see a consistent prefix of the log while writers append.
func TestConcurrentAppendAndRead(t *testing.T) {
	l := mustOpen(t, t.TempDir(), Options{SegmentSize: 512, Sync: SyncNever})

	const writers, perWriter = 4, 200
	var wg sync.WaitGroup
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				if _, err := l.Append([]byte(fmt.Sprintf("w%d-%d", w, i))); err != nil {
					t.Errorf("Append: %v", err)
					return
				}
			}
		}(w)
	}

	stop := make(chan struct{})
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		for {
			select {
			case <-stop:
				return
			default:
			}
			n := l.Len()
			var next uint64
			err := l.Read(0, int(n), func(i uint64, p []byte) error {
				if i != next || len(p) == 0 {
					return fmt.Errorf("index %d (want %d), %d bytes", i, next, len(p))
				}
				next++
				return nil
			})
			if err != nil {
				t.Errorf("Read: %v", err)
				return
			}
			if next != n {
				t.Errorf("read %d records, want %d", next, n)
				return
			}
		}
	}()

	wg.Wait()
	close(stop)
	<-readerDone

	if got := l.Len(); got != writers*perWriter {
		t.Fatalf("Len = %d, want %d", got, writers*perWriter)
	}
}

func appendBytes(t *testing.T, path string, b []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(b); err != nil {
		t.Fatal(err)
	}
}

// --- telling damage from an interrupted write -------------------------------

// frameOffsets returns the file offset of every frame in a segment, found the
// way recovery finds them.
func frameOffsets(t *testing.T, path string) []int64 {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, _ := f.Stat()
	var offs []int64
	end, damage, err := scanFrames(f, headerSize, info.Size(), func(off int64, _ uint32) { offs = append(offs, off) })
	if err != nil || damage != "" || end != info.Size() {
		t.Fatalf("segment is not clean: end %d of %d, damage %q, err %v", end, info.Size(), damage, err)
	}
	return offs
}

func flipBit(t *testing.T, path string, off int64) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	b[off] ^= 0x10
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

func tornFiles(t *testing.T, dir string) []string {
	t.Helper()
	matches, _ := filepath.Glob(filepath.Join(dir, "*.torn-*"))
	return matches
}

// One flipped bit in an old record must not cost every record after it. Those
// records were acknowledged as durable, so the damage cannot be an
// interrupted write, and recovery has to stop and say so instead of cutting
// the log back.
func TestDamageBeforeDurableRecordsIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name   string
		within int64 // byte within the damaged frame
	}{
		{"payload", frameHeaderSize + 3},
		{"length field", 0},
		{"length field high byte", 2},
		{"checksum field", 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			l := mustOpen(t, dir, Options{})
			appendN(t, l, 0, 40)
			l.Close()

			path := lastSegment(t, dir)
			offs := frameOffsets(t, path)
			flipBit(t, path, offs[2]+tc.within)
			damaged, _ := os.ReadFile(path)

			_, err := Open(dir, Options{})
			if !errors.Is(err, ErrCorrupt) {
				t.Fatalf("Open error = %v, want ErrCorrupt", err)
			}
			// The message has to be something an operator can act on.
			for _, want := range []string{path, "not an interrupted write", "backup", fmt.Sprint(offs[2])} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error does not mention %q: %v", want, err)
				}
			}
			if after, _ := os.ReadFile(path); !bytes.Equal(after, damaged) {
				t.Fatal("Open modified a log it refused to open")
			}
			if files := tornFiles(t, dir); len(files) != 0 {
				t.Fatalf("Open set bytes aside from a log it refused to open: %v", files)
			}
		})
	}
}

// A batch is written with one write call, so a crash can tear any part of it
// and leave later records of the same batch intact. That is still an
// interrupted write: nothing in the batch was acknowledged.
func TestTornBatchIsATornTail(t *testing.T) {
	for _, damagedFrame := range []int{0, 2} {
		t.Run(fmt.Sprintf("frame %d of the batch", damagedFrame), func(t *testing.T) {
			dir := t.TempDir()
			l := mustOpen(t, dir, Options{})
			appendN(t, l, 0, 30)
			batch := [][]byte{record(30), record(31), record(32), record(33), record(34)}
			if _, err := l.Append(batch...); err != nil {
				t.Fatal(err)
			}
			l.Close()

			path := lastSegment(t, dir)
			offs := frameOffsets(t, path)
			flipBit(t, path, offs[30+damagedFrame]+frameHeaderSize+1)

			l = mustOpen(t, dir, Options{})
			want := 30 + damagedFrame // the batch survives up to the damage: prefix-durable
			checkRecords(t, readAll(t, l), want)
			if l.Dropped() == 0 || len(tornFiles(t, dir)) != 1 {
				t.Fatalf("dropped %d bytes, quarantined %v", l.Dropped(), tornFiles(t, dir))
			}
			appendN(t, l, want, 2)
		})
	}
}

// Without an fsync per write, a crash can lose any of the writes since the
// last flush, including ones in the middle. Recovery keeps the log up to the
// first damaged record, as it always has.
func TestUnsyncedTailIsCutAtTheFirstDamage(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{Sync: SyncNever})
	appendN(t, l, 0, 40)
	l.Close()

	path := lastSegment(t, dir)
	offs := frameOffsets(t, path)
	flipBit(t, path, offs[10]+frameHeaderSize)

	l = mustOpen(t, dir, Options{Sync: SyncNever})
	checkRecords(t, readAll(t, l), 10)
	if len(tornFiles(t, dir)) != 1 {
		t.Fatalf("quarantined %v", tornFiles(t, dir))
	}
}

// Once a flush has happened, records written before it are protected under
// any policy: a later batch vouches for them.
func TestExplicitSyncProtectsEarlierRecords(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{Sync: SyncNever})
	appendN(t, l, 0, 20)
	if err := l.Sync(); err != nil {
		t.Fatal(err)
	}
	appendN(t, l, 20, 5) // the first of these is written after the flush
	l.Close()

	path := lastSegment(t, dir)
	offs := frameOffsets(t, path)
	flipBit(t, path, offs[10]+frameHeaderSize)
	if _, err := Open(dir, Options{Sync: SyncNever}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("damage before a flush: Open error = %v, want ErrCorrupt", err)
	}
}

// A log that survives reopening keeps protecting what it held: the first
// batch after an open under SyncAlways vouches for everything before it.
func TestReopenedLogProtectsEarlierRecords(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{Sync: SyncNever})
	appendN(t, l, 0, 20) // none of these is known to be flushed
	l.Close()
	l = mustOpen(t, dir, Options{}) // SyncAlways flushes what it finds
	appendN(t, l, 20, 1)
	l.Close()

	path := lastSegment(t, dir)
	offs := frameOffsets(t, path)
	flipBit(t, path, offs[5]+frameHeaderSize)
	if _, err := Open(dir, Options{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open error = %v, want ErrCorrupt", err)
	}
}

// Recovery must never destroy bytes it could not first set aside.
func TestTornTailIsKeptOrNothingChanges(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("directory permissions do not bind root")
	}
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{})
	appendN(t, l, 0, 5)
	l.Close()
	path := lastSegment(t, dir)
	appendBytes(t, path, []byte{0x0b, 0x00, 0x00})
	before, _ := os.ReadFile(path)

	if err := os.Chmod(dir, 0o555); err != nil { // files inside stay writable; new ones cannot be created
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o755)
	if probe, err := os.Create(filepath.Join(dir, "probe")); err == nil {
		probe.Close()
		t.Skip("this filesystem does not enforce directory permissions")
	}
	if _, err := Open(dir, Options{}); err == nil {
		t.Fatal("Open succeeded although the torn tail could not be set aside")
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, before) {
		t.Fatal("Open cut bytes it could not set aside")
	}

	os.Chmod(dir, 0o755)
	l = mustOpen(t, dir, Options{})
	checkRecords(t, readAll(t, l), 5)
}

// A crash while creating a segment can also leave a file of the right length
// whose bytes never reached the disk.
func TestZeroFilledNewSegmentIsReset(t *testing.T) {
	dir := t.TempDir()
	opts := Options{SegmentSize: 128}
	l := mustOpen(t, dir, opts)
	appendN(t, l, 0, 40)
	n := int(l.Len())
	l.Close()

	next := filepath.Join(dir, fmt.Sprintf("%020d%s", n, segmentSuffix))
	if err := os.WriteFile(next, make([]byte, headerSize), 0o644); err != nil {
		t.Fatal(err)
	}
	l = mustOpen(t, dir, opts)
	checkRecords(t, readAll(t, l), n)
	appendN(t, l, n, 3)
	l.Close()
	l = mustOpen(t, dir, opts)
	checkRecords(t, readAll(t, l), n+3)

	// A header that is wrong but not blank is still refused: that file may
	// hold records in a format this version does not know.
	dir = t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "00000000000000000000.wal"), []byte("HFWAL\x00\x00\x09"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir, Options{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("unknown format version: Open error = %v, want ErrCorrupt", err)
	}
}

// failingReaderAt returns an I/O error for reads that touch one offset.
type failingReaderAt struct {
	data []byte
	bad  int64
}

func (f failingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off <= f.bad && f.bad < off+int64(len(p)) {
		return 0, errors.New("input/output error")
	}
	if off >= int64(len(f.data)) {
		return 0, io.EOF
	}
	n := copy(p, f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// A read that fails says nothing about the data. Treating it as damage would
// let a transient I/O error truncate a healthy log.
func TestReadErrorIsNotDamage(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{})
	appendN(t, l, 0, 20)
	l.Close()
	data, _ := os.ReadFile(lastSegment(t, dir))

	end, damage, err := scanFrames(failingReaderAt{data, int64(len(data)) / 2}, headerSize, int64(len(data)), func(int64, uint32) {})
	if err == nil {
		t.Fatalf("scanFrames reported damage %q at %d instead of the read error", damage, end)
	}
	if _, err := durableFrameAfter(failingReaderAt{data, int64(len(data)) - 4}, headerSize, int64(len(data))); err == nil {
		t.Fatal("durableFrameAfter swallowed a read error")
	}
}

// If the search for intact records gives up, the answer is "unknown", and
// unknown must not be treated as an interrupted write.
func TestUndecidedDamageIsRefused(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{Sync: SyncNever})
	appendN(t, l, 0, 40)
	l.Close()
	path := lastSegment(t, dir)
	offs := frameOffsets(t, path)
	flipBit(t, path, offs[10]+2) // framing is lost, so recovery has to search
	damaged, _ := os.ReadFile(path)

	old := resyncBudget
	resyncBudget = 0
	defer func() { resyncBudget = old }()
	if _, err := Open(dir, Options{Sync: SyncNever}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("Open error = %v, want ErrCorrupt", err)
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(after, damaged) {
		t.Fatal("Open modified a log it refused to open")
	}
}

// Frame kinds must never be visible in what is read back, and every record
// size up to the limit must fit beside them.
func TestFrameKindsDoNotLeak(t *testing.T) {
	if MaxRecordSize > lengthMask {
		t.Fatalf("MaxRecordSize %d does not fit in %d bits", MaxRecordSize, lengthBits)
	}
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{Sync: SyncNever})
	big := bytes.Repeat([]byte("x"), 3<<20)
	want := [][]byte{[]byte("a"), big, []byte("b"), []byte("c"), big[:70000]}
	if _, err := l.Append(want[0]); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(want[1:4]...); err != nil {
		t.Fatal(err)
	}
	if err := l.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(want[4]); err != nil {
		t.Fatal(err)
	}
	check := func(l *Log) {
		t.Helper()
		got := readAll(t, l)
		if len(got) != len(want) {
			t.Fatalf("read %d records, want %d", len(got), len(want))
		}
		for i := range want {
			if !bytes.Equal(got[i], want[i]) {
				t.Fatalf("record %d differs (%d bytes, want %d)", i, len(got[i]), len(want[i]))
			}
		}
	}
	check(l)
	l.Close()

	// Kinds as written: first batch of a new log vouches for the header;
	// the next batch follows unflushed bytes; the one after a flush vouches
	// again.
	f, err := os.Open(lastSegment(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	info, _ := f.Stat()
	var kinds []uint32
	if _, _, err := scanFrames(f, headerSize, info.Size(), func(_ int64, kind uint32) { kinds = append(kinds, kind) }); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if fmt.Sprint(kinds) != fmt.Sprint([]uint32{kindDurable, kindFirst, kindCont, kindCont, kindDurable}) {
		t.Fatalf("frame kinds = %v", kinds)
	}
	check(mustOpen(t, dir, Options{}))
}

// No run of ordinary text may parse as a frame header; the search through a
// damaged region relies on it.
func TestTextIsNeverAFrameHeader(t *testing.T) {
	for b := 0x09; b < 0x7f; b++ {
		word := uint32(b)<<24 | 0x00414243
		if _, _, problem := parseLength(word, MaxRecordSize); problem == "" {
			t.Errorf("a length word ending in byte %#x parses as a frame", b)
		}
	}
}

func TestEmpty(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "log")
	if !Empty(dir) {
		t.Fatal("a directory that does not exist holds records")
	}
	l := mustOpen(t, dir, Options{})
	if !Empty(dir) {
		t.Fatal("a log nothing was appended to holds records")
	}
	if _, err := l.Append([]byte("one")); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if Empty(dir) {
		t.Fatal("a log with a record is empty")
	}
}

// frameKinds returns the kind of every frame in the last segment.
func frameKinds(t *testing.T, dir string) []uint32 {
	t.Helper()
	f, err := os.Open(lastSegment(t, dir))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	info, _ := f.Stat()
	var kinds []uint32
	if _, _, err := scanFrames(f, headerSize, info.Size(), func(_ int64, kind uint32) { kinds = append(kinds, kind) }); err != nil {
		t.Fatal(err)
	}
	return kinds
}

// Group commit must not weaken recovery: the first batch of every group is
// written after the previous flush finished, so it vouches for everything
// before it. Damage in an acknowledged group that is not the last one is
// therefore refused as corruption, never cut off as a torn write.
func TestEveryGroupVouchesForTheOnesBefore(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{})
	group := func(batches ...[]byte) {
		t.Helper()
		var last uint64
		for _, b := range batches {
			first, err := l.Enqueue(b)
			if err != nil {
				t.Fatal(err)
			}
			last = first + 1
		}
		if err := l.SyncTo(last); err != nil {
			t.Fatal(err)
		}
	}
	group(record(0))
	group(record(1), record(2), record(3))
	group(record(4))
	l.Close()
	if got, want := fmt.Sprint(frameKinds(t, dir)), fmt.Sprint([]uint32{kindDurable, kindDurable, kindFirst, kindFirst, kindDurable}); got != want {
		t.Fatalf("frame kinds = %s, want %s", got, want)
	}

	path := lastSegment(t, dir)
	offs := frameOffsets(t, path)
	intact, _ := os.ReadFile(path)
	flipBit(t, path, offs[2]+frameHeaderSize) // inside the middle group
	if _, err := Open(dir, Options{}); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("damage in an acknowledged group: Open error = %v, want ErrCorrupt", err)
	}

	// Damage in the last group is indistinguishable from a torn write.
	os.WriteFile(path, intact, 0o644)
	flipBit(t, path, offs[4]+frameHeaderSize)
	l = mustOpen(t, dir, Options{})
	checkRecords(t, readAll(t, l), 4)
}

// Writers that arrive while a flush is in progress are all covered by the
// next one: N concurrent writers cost two fsyncs, not N.
func TestConcurrentWritersShareAFlush(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{})
	var syncs int
	var mu sync.Mutex
	release := make(chan struct{})
	beforeGroupSync = func() {
		mu.Lock()
		syncs++
		first := syncs == 1
		mu.Unlock()
		if first {
			<-release // hold the first flush open while the others queue up
		}
	}
	defer func() { beforeGroupSync = nil }()

	const writers = 16
	errs := make(chan error, writers)
	if _, err := l.Enqueue(record(0)); err != nil {
		t.Fatal(err)
	}
	go func() { errs <- l.SyncTo(1) }()
	for !l.waitingLeader() {
		runtime.Gosched()
	}
	for i := 1; i < writers; i++ {
		go func() {
			first, err := l.Enqueue(record(i))
			if err == nil {
				err = l.SyncTo(first + 1)
			}
			errs <- err
		}()
	}
	for l.Len() < writers {
		runtime.Gosched()
	}
	close(release)
	for i := 0; i < writers; i++ {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if syncs != 2 {
		t.Fatalf("%d writers took %d fsyncs, want 2", writers, syncs)
	}
	got := readAll(t, l)
	if len(got) != writers {
		t.Fatalf("read %d records, want %d", len(got), writers)
	}
	// The second group arrived while the first was being flushed, but was
	// written only after it: its first frame vouches for the first group.
	l.Close()
	if kinds := frameKinds(t, dir); kinds[0] != kindDurable || kinds[1] != kindDurable {
		t.Fatalf("frame kinds = %v; both groups should start with a vouching frame", kinds)
	}
}

// Queued records are part of the log for readers before they are flushed.
func TestQueuedRecordsAreReadable(t *testing.T) {
	l := mustOpen(t, t.TempDir(), Options{})
	appendN(t, l, 0, 3)
	for i := 3; i < 6; i++ {
		if _, err := l.Enqueue(record(i)); err != nil {
			t.Fatal(err)
		}
	}
	if l.Len() != 6 {
		t.Fatalf("Len = %d, want 6", l.Len())
	}
	if _, _, err := l.Frame(5, -1); err != nil {
		t.Fatalf("Frame of a queued record: %v", err)
	}
	checkRecords(t, readAll(t, l), 6)
	if err := l.SyncTo(6); err != nil {
		t.Fatal(err)
	}
}

// Many writers at once, with segments rotating under them: every record lands
// once, in index order, and survives a reopen.
func TestGroupCommitUnderLoad(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{SegmentSize: 4 << 10})
	const writers, each = 12, 40
	var wg sync.WaitGroup
	got := make([][]uint64, writers)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				p := []byte(fmt.Sprintf("w%02d-%03d", w, i))
				first, err := l.Enqueue(p, p)
				if err == nil {
					err = l.SyncTo(first + 2)
				}
				if err != nil {
					t.Error(err)
					return
				}
				got[w] = append(got[w], first)
			}
		}(w)
	}
	wg.Wait()
	l.Close()
	l = mustOpen(t, dir, Options{SegmentSize: 4 << 10})
	if l.Len() != writers*each*2 || l.Segments() < 3 {
		t.Fatalf("Len %d, segments %d", l.Len(), l.Segments())
	}
	byIndex := map[uint64]string{}
	l.Read(0, int(l.Len()), func(i uint64, p []byte) error { byIndex[i] = string(p); return nil })
	for w := range got {
		for i, first := range got[w] {
			want := fmt.Sprintf("w%02d-%03d", w, i)
			if byIndex[first] != want || byIndex[first+1] != want {
				t.Fatalf("records %d,%d = %q,%q, want %q", first, first+1, byIndex[first], byIndex[first+1], want)
			}
		}
	}
}

// copyDir copies the segment files of src into a new temporary directory, so
// that a test can open (and so possibly modify) a committed fixture.
func copyDir(t *testing.T, src string) string {
	t.Helper()
	dst := t.TempDir()
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dst
}

// A log written by Holdfast 0.1.0 (40 records in segments of 128 bytes, made
// with that release's wal package) opens, reads back and takes new records.
// Every later version must keep reading it: the release notes promise so.
func TestReadsTheV010Format(t *testing.T) {
	dir := copyDir(t, filepath.Join("testdata", "v0.1.0"))
	l := mustOpen(t, dir, Options{SegmentSize: 128})
	checkRecords(t, readAll(t, l), 40)
	appendN(t, l, 40, 10)
	l.Close()
	l = mustOpen(t, dir, Options{SegmentSize: 128})
	checkRecords(t, readAll(t, l), 50)
}

// Segment names are the record counts that open trusts without reading the
// records. A name out of sequence, beyond any reachable index or repeated
// is refused at open, before it can become the log's length.
func TestMisnamedSegmentIsRefused(t *testing.T) {
	cases := []struct {
		name string
		mess func(t *testing.T, dir string, files []segmentFile)
	}{
		{"a closed segment's successor claims too many records", func(t *testing.T, dir string, files []segmentFile) {
			// The segment after the first claims to start far beyond what the
			// first one's size can hold.
			rename(t, dir, files[1].name, fmt.Sprintf("%020d%s", uint64(1)<<40, segmentSuffix))
		}},
		{"the largest uint64 next to the first segment", func(t *testing.T, dir string, files []segmentFile) {
			rename(t, dir, files[len(files)-1].name, "18446744073709551615"+segmentSuffix)
		}},
		{"a single segment beyond the largest index", func(t *testing.T, dir string, files []segmentFile) {
			for _, f := range files[1:] {
				if err := os.Remove(filepath.Join(dir, f.name)); err != nil {
					t.Fatal(err)
				}
			}
			rename(t, dir, files[0].name, fmt.Sprintf("%d%s", maxIndex+1, segmentSuffix))
		}},
		{"two names for the same first record", func(t *testing.T, dir string, files []segmentFile) {
			b, err := os.ReadFile(filepath.Join(dir, files[1].name))
			if err != nil {
				t.Fatal(err)
			}
			short := strings.TrimLeft(strings.TrimSuffix(files[1].name, segmentSuffix), "0") + segmentSuffix
			if err := os.WriteFile(filepath.Join(dir, short), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			opts := Options{SegmentSize: 128}
			l := mustOpen(t, dir, opts)
			appendN(t, l, 0, 40)
			l.Close()
			files, err := segmentFiles(dir)
			if err != nil || len(files) < 3 {
				t.Fatalf("segmentFiles: %v (found %d)", err, len(files))
			}
			c.mess(t, dir, files)
			if l, err := Open(dir, opts); !errors.Is(err, ErrCorrupt) {
				if err == nil {
					l.Close()
				}
				t.Fatalf("Open error = %v, want ErrCorrupt", err)
			}
		})
	}
}

func rename(t *testing.T, dir, from, to string) {
	t.Helper()
	if err := os.Rename(filepath.Join(dir, from), filepath.Join(dir, to)); err != nil {
		t.Fatal(err)
	}
}

// A log at the largest supported index refuses further records instead of
// letting the index wrap around to 0.
func TestIndexNeverWraps(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{})
	l.Close()
	files, _ := segmentFiles(dir)
	rename(t, dir, files[0].name, fmt.Sprintf("%020d%s", maxIndex-1, segmentSuffix))

	l = mustOpen(t, dir, Options{})
	if idx, err := l.Append(record(0)); err != nil || idx != maxIndex-1 {
		t.Fatalf("Append = %d, %v; want %d, nil", idx, err, maxIndex-1)
	}
	if _, err := l.Append(record(1)); !errors.Is(err, ErrLogFull) {
		t.Fatalf("Append past the largest index: error = %v, want ErrLogFull", err)
	}
	if _, err := l.Append(); err != nil {
		t.Fatalf("an empty Append at the largest index: %v", err)
	}
	if got := l.Len(); got != maxIndex {
		t.Fatalf("Len = %d, want %d", got, maxIndex)
	}
}
