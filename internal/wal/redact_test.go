package wal

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
)

// redacted is what record i is replaced with in these tests: longer than the
// original for some records and shorter for others, so that frames move.
func redacted(i int) []byte {
	if i%2 == 0 {
		return []byte(fmt.Sprintf("purged-%04d-with-a-longer-payload", i))
	}
	return []byte(fmt.Sprintf("p%d", i))
}

// segmentBytes returns the bytes of every segment file in dir, by name.
func segmentBytes(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files, err := segmentFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string][]byte{}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(dir, f.name))
		if err != nil {
			t.Fatal(err)
		}
		out[f.name] = b
	}
	return out
}

// allKinds returns the frame kinds of every segment in dir, in log order.
func allKinds(t *testing.T, dir string) []uint32 {
	t.Helper()
	files, err := segmentFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []uint32
	for _, sf := range files {
		f, err := os.Open(filepath.Join(dir, sf.name))
		if err != nil {
			t.Fatal(err)
		}
		info, _ := f.Stat()
		_, damage, err := scanFrames(f, headerSize, info.Size(), func(_ int64, kind uint32) { kinds = append(kinds, kind) })
		f.Close()
		if err != nil || damage != "" {
			t.Fatalf("%s: %v %s", sf.name, err, damage)
		}
	}
	return kinds
}

// wantAfter is the log's records once the indexes in replaced were redacted.
func wantAfter(n int, replaced []int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = record(i)
	}
	for _, i := range replaced {
		out[i] = redacted(i)
	}
	return out
}

func replacements(indexes ...int) map[uint64][]byte {
	m := map[uint64][]byte{}
	for _, i := range indexes {
		m[uint64(i)] = redacted(i)
	}
	return m
}

func sameRecords(t *testing.T, got, want [][]byte) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d records, want %d", len(got), len(want))
	}
	for i := range got {
		if !bytes.Equal(got[i], want[i]) {
			t.Fatalf("record %d = %q, want %q", i, got[i], want[i])
		}
	}
}

// Redact replaces records in closed segments, and nothing else changes: not
// the number of records, their indexes, the segment names, or what each
// frame's kind says about how it was written.
func TestRedactReplacesRecords(t *testing.T) {
	dir := t.TempDir()
	opts := Options{SegmentSize: 128}
	l := mustOpen(t, dir, opts)
	appendN(t, l, 0, 40)
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	namesBefore := mapKeysOf(segmentBytes(t, dir))
	kindsBefore := allKinds(t, dir)

	replaced := []int{0, 3, 4, 17, 38, 39}
	segs, err := l.Redact(replacements(replaced...))
	if err != nil {
		t.Fatalf("Redact: %v", err)
	}
	if segs != 3 {
		t.Fatalf("rewrote %d segments, want 3: the ones holding records 0-6, 14-20 and 35-39", segs)
	}
	want := wantAfter(40, replaced)
	sameRecords(t, readAll(t, l), want)
	if l.Len() != 40 {
		t.Fatalf("Len = %d", l.Len())
	}
	if got := mapKeysOf(segmentBytes(t, dir)); strings.Join(got, ",") != strings.Join(namesBefore, ",") {
		t.Fatalf("segment names changed:\n%v\n%v", namesBefore, got)
	}
	if got := allKinds(t, dir); fmt.Sprint(got) != fmt.Sprint(kindsBefore) {
		t.Fatalf("frame kinds changed:\n%v\n%v", kindsBefore, got)
	}
	// Frame finds the records where they are now.
	for _, i := range []uint64{3, 5, 39} {
		if _, _, err := l.Frame(i, -1); err != nil {
			t.Fatalf("Frame(%d): %v", i, err)
		}
	}
	// Size follows the files.
	var size int64
	for _, b := range segmentBytes(t, dir) {
		size += int64(len(b))
	}
	if l.Size() != size {
		t.Fatalf("Size = %d, files hold %d", l.Size(), size)
	}

	// Appending goes on, and all of it survives a reopen.
	appendN(t, l, 40, 5)
	l.Close()
	l = mustOpen(t, dir, opts)
	want = append(want, record(40), record(41), record(42), record(43), record(44))
	sameRecords(t, readAll(t, l), want)

	// Redacting again with the same payloads changes nothing.
	before := segmentBytes(t, dir)
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Redact(replacements(replaced...)); err != nil {
		t.Fatal(err)
	}
	after := segmentBytes(t, dir)
	for name, b := range before {
		if !bytes.Equal(after[name], b) {
			t.Fatalf("redacting again rewrote %s differently", name)
		}
	}
}

func mapKeysOf[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// Redact refuses anything it cannot do exactly, and then changes nothing.
func TestRedactRefuses(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{SegmentSize: 128})
	appendN(t, l, 0, 40)
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	appendN(t, l, 40, 2) // records 40 and 41 are in the active segment
	if _, _, err := l.DropBefore(7); err != nil {
		t.Fatal(err)
	}
	before := segmentBytes(t, dir)

	cases := []struct {
		name string
		reps map[uint64][]byte
		want error
	}{
		{"a record in the active segment", map[uint64][]byte{3 + 7: []byte("x"), 40: []byte("x")}, nil},
		{"a record past the end", map[uint64][]byte{99: []byte("x")}, nil},
		{"a record compacted away", map[uint64][]byte{2: []byte("x")}, ErrCompacted},
		{"an empty record", map[uint64][]byte{10: nil}, ErrEmpty},
		{"an oversized record", map[uint64][]byte{10: make([]byte, MaxRecordSize+1)}, ErrTooLarge},
	}
	for _, c := range cases {
		segs, err := l.Redact(c.reps)
		if err == nil || segs != 0 {
			t.Fatalf("%s: Redact = %d, %v; want an error", c.name, segs, err)
		}
		if c.want != nil && !errors.Is(err, c.want) {
			t.Fatalf("%s: %v, want %v", c.name, err, c.want)
		}
	}
	if segs, err := l.Redact(nil); err != nil || segs != 0 {
		t.Fatalf("nothing to redact: %d, %v", segs, err)
	}
	after := segmentBytes(t, dir)
	if len(after) != len(before) {
		t.Fatalf("segments changed")
	}
	for name, b := range before {
		if !bytes.Equal(after[name], b) {
			t.Fatalf("%s changed although every Redact was refused", name)
		}
	}
	l.Close()
	if _, err := l.Redact(replacements(10)); !errors.Is(err, ErrClosed) {
		t.Fatalf("Redact on a closed log: %v", err)
	}
}

// A crash at any step of a redaction leaves every segment either exactly as
// it was or exactly as Redact meant to write it, never something in between,
// and the log opens with each record either old or redacted.
func TestRedactIsCrashSafe(t *testing.T) {
	dir := t.TempDir()
	opts := Options{SegmentSize: 128}
	l := mustOpen(t, dir, opts)
	appendN(t, l, 0, 40)
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	replaced := []int{1, 2, 15, 30}
	old := segmentBytes(t, dir)

	type state struct {
		step string
		dir  string
	}
	var states []state
	AfterRedactStep = func(step, path string) {
		d := copyDir(t, dir)
		states = append(states, state{fmt.Sprintf("%s %s #%d", step, filepath.Base(path), len(states)), d})
	}
	defer func() { AfterRedactStep = nil }()
	if _, err := l.Redact(replacements(replaced...)); err != nil {
		t.Fatal(err)
	}
	AfterRedactStep = nil
	l.Close()
	redactedFiles := segmentBytes(t, dir)

	steps := map[string]int{}
	for _, s := range states {
		steps[strings.Fields(s.step)[0]]++
	}
	// Three segments hold the records; each is copied, renamed and synced.
	if steps["copied"] != 3 || steps["renamed"] != 3 || steps["synced"] != 3 {
		t.Fatalf("steps captured: %v", steps)
	}

	for _, s := range states {
		t.Run(s.step, func(t *testing.T) {
			files := segmentBytes(t, s.dir)
			if len(files) != len(old) {
				t.Fatalf("%d segments, want %d", len(files), len(old))
			}
			rewritten := map[uint64]bool{}
			for name, b := range files {
				switch {
				case bytes.Equal(b, old[name]):
				case bytes.Equal(b, redactedFiles[name]):
					first, _ := parseName(name)
					rewritten[first] = true
				default:
					t.Fatalf("%s is neither the old segment nor the new one", name)
				}
			}
			l := mustOpen(t, s.dir, opts)
			got := readAll(t, l)
			for i, p := range got {
				if !bytes.Equal(p, record(i)) && !bytes.Equal(p, redacted(i)) {
					t.Fatalf("record %d = %q", i, p)
				}
			}
			// Leftover copies are not segments and are removed on open.
			entries, _ := os.ReadDir(s.dir)
			for _, e := range entries {
				if strings.HasSuffix(e.Name(), redactSuffix) {
					t.Fatalf("leftover %s after open", e.Name())
				}
			}
			// Redacting again finishes the job.
			if _, err := l.Redact(replacements(replaced...)); err != nil {
				t.Fatal(err)
			}
			sameRecords(t, readAll(t, l), wantAfter(40, replaced))
		})
	}
}

func parseName(name string) (uint64, bool) {
	var first uint64
	_, err := fmt.Sscanf(strings.TrimSuffix(name, segmentSuffix), "%d", &first)
	return first, err == nil
}

// Readers running while a redaction swaps segments see each record either
// old or redacted, and never an error.
func TestRedactWhileReading(t *testing.T) {
	dir := t.TempDir()
	l := mustOpen(t, dir, Options{SegmentSize: 128})
	appendN(t, l, 0, 40)
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for r := 0; r < 4; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				err := l.Read(0, 40, func(i uint64, p []byte) error {
					if !bytes.Equal(p, record(int(i))) && !bytes.Equal(p, redacted(int(i))) {
						return fmt.Errorf("record %d = %q", i, p)
					}
					return nil
				})
				if err != nil {
					errs <- err
					return
				}
			}
		}()
	}
	for i := 0; i < 40; i += 3 {
		if _, err := l.Redact(replacements(i)); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
}

// Opening and reading a log written by 0.1.0 rewrites none of it; a copy of
// it can be redacted like any other log.
func TestRedactTheV010Format(t *testing.T) {
	fixture := filepath.Join("testdata", "v0.1.0")
	dir := copyDir(t, fixture)
	l := mustOpen(t, dir, Options{SegmentSize: 128})
	checkRecords(t, readAll(t, l), 40)
	l.Close()
	orig := segmentBytes(t, fixture)
	for name, b := range segmentBytes(t, dir) {
		if !bytes.Equal(b, orig[name]) {
			t.Fatalf("opening and reading the 0.1.0 log changed %s", name)
		}
	}

	l = mustOpen(t, dir, Options{SegmentSize: 128})
	if err := l.Rotate(); err != nil {
		t.Fatal(err)
	}
	replaced := []int{0, 20, 39}
	if _, err := l.Redact(replacements(replaced...)); err != nil {
		t.Fatal(err)
	}
	l.Close()
	l = mustOpen(t, dir, Options{SegmentSize: 128})
	sameRecords(t, readAll(t, l), wantAfter(40, replaced))
}
