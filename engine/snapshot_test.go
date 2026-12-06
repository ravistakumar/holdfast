package engine

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravistakumar/holdfast/internal/wal"
)

// copyDir copies a directory tree, as a crash at this moment would leave it.
func copyDir(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, path)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if rel == "LOCK" {
			// The running engine holds it (on Windows, so exclusively that it
			// cannot even be read), and a crash releases it: a copy standing
			// for the directory after a crash has none, and opening makes one.
			return nil
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.Create(target)
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// filesContaining lists the files under dir whose bytes contain needle.
func filesContaining(t *testing.T, dir, needle string) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		if b, err := os.ReadFile(path); err == nil && bytes.Contains(b, []byte(needle)) {
			out = append(out, filepath.Base(path))
		}
		return nil
	})
	return out
}

// snapshotFixture writes the workload with periodic snapshots and closes the
// engine. It returns the data directory, the options and what the namespace
// holds.
func snapshotFixture(t *testing.T) (string, Options, string) {
	t.Helper()
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SnapshotEvery = 9
	e := open(t, opts)
	workload(t, e.Namespace("agent"))
	want := dump(t, e.Namespace("agent"))
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	return dir, opts, want
}

// A snapshot that is damaged, from another format or configuration, ahead of
// the log or made from a different history is ignored: the namespace opens
// from an older snapshot or from the log, exactly as it was.
func TestUnusableSnapshotIsIgnored(t *testing.T) {
	base, opts, want := snapshotFixture(t)
	snapFile := func(dir string) string {
		snaps := must(listSnapshots(filepath.Join(dir, "namespaces", "agent")))(t)
		return snaps[len(snaps)-1].path
	}
	rewrite := func(path string, change func([]byte) []byte) {
		b := must(os.ReadFile(path))(t)
		if err := os.WriteFile(path, change(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// A longer and a different history of the same namespace, to take
	// snapshots from.
	longer, _, _ := snapshotFixture(t)
	{
		o := testOptions(longer)
		e := open(t, o)
		for i := 0; i < 3; i++ {
			must(e.Namespace("agent").AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("later %d", i)}))(t)
		}
		e.Close()
	}
	other := t.TempDir()
	{
		o := testOptions(other)
		o.SnapshotEvery = 9
		o.Now = (&fakeClock{t: time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC), step: time.Second}).Now
		e := open(t, o)
		workload(t, e.Namespace("agent"))
		e.Close()
	}

	cases := []struct {
		name   string
		damage func(path string)
		opts   func(Options) Options
	}{
		{"truncated", func(p string) { rewrite(p, func(b []byte) []byte { return b[:len(b)/2] }) }, nil},
		{"empty", func(p string) { rewrite(p, func([]byte) []byte { return nil }) }, nil},
		{"corrupted", func(p string) {
			rewrite(p, func(b []byte) []byte { b[len(b)/2] ^= 0x01; return b })
		}, nil},
		{"newer format", func(p string) {
			rewrite(p, func(b []byte) []byte { b[len(snapMagic)-1] = 2; return b })
		}, nil},
		{"ahead of the log", func(p string) {
			src := snapFile(longer)
			os.Remove(p)
			copyDir(t, src, filepath.Join(filepath.Dir(p), filepath.Base(src)))
		}, nil},
		{"another history", func(p string) {
			src := snapFile(other)
			if filepath.Base(src) != filepath.Base(p) {
				t.Fatalf("the other history ends at %s, not %s", filepath.Base(src), filepath.Base(p))
			}
			copyDir(t, src, p)
		}, nil},
		{"other history bound", func(string) {}, func(o Options) Options { o.StateHistory = 3; return o }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			copyDir(t, base, dir)
			bad := snapFile(dir)
			tc.damage(bad)
			// Whatever was put in place of the newest snapshot is now the
			// newest file; remember it to check that it was discarded.
			bad = snapFile(dir)
			o := opts
			o.Dir = dir
			expect := want
			if tc.opts != nil {
				o = tc.opts(o)
				// A different configuration gives a different (correct)
				// state: what a replay of the whole log gives.
				ref := t.TempDir()
				copyDir(t, base, ref)
				for _, s := range must(listSnapshots(filepath.Join(ref, "namespaces", "agent")))(t) {
					os.Remove(s.path)
				}
				ro := o
				ro.Dir, ro.SnapshotEvery = ref, -1
				re := open(t, ro)
				expect = dump(t, re.Namespace("agent"))
				re.Close()
			}
			o.SnapshotEvery = -1 // keep what is on disk as it is after the open
			e := open(t, o)
			if got := dump(t, e.Namespace("agent")); got != expect {
				t.Fatalf("state differs\n--- want ---\n%s\n--- got ---\n%s", expect, got)
			}
			if _, err := os.Stat(bad); !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("the unusable snapshot %s is still there (%v)", filepath.Base(bad), err)
			}
		})
	}
}

// crashStates runs fn, which writes a snapshot or compacts, and returns a
// copy of the data directory as it was at each step of that work: what a
// crash at that step would leave.
func crashStates(t *testing.T, dir string, fn func()) map[string]string {
	t.Helper()
	var mu sync.Mutex
	states := map[string]string{}
	capture := func(step string) {
		mu.Lock()
		defer mu.Unlock()
		for i := 1; ; i++ {
			key := fmt.Sprintf("%s#%d", step, i)
			if _, dup := states[key]; !dup {
				states[key] = filepath.Join(t.TempDir(), key)
				copyDir(t, dir, states[key])
				return
			}
		}
	}
	crashPoint = capture
	wal.AfterDrop = func(string) { capture("segment-dropped") }
	defer func() { crashPoint, wal.AfterDrop = nil, nil }()
	fn()
	return states
}

// A crash at any step of writing a snapshot or compacting leaves a namespace
// that opens with everything that had been written. (scripts/e2e.py does the
// same with kill -9 against the real binary.)
func TestCrashWhileSnapshottingOrCompacting(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SegmentSize = 2048 // several segments before the base
	opts.SnapshotEvery = -1 // snapshots only when asked, so the steps are known
	opts.RetainRecords = 20
	e := open(t, opts)
	ns := e.Namespace("agent")
	add := func(n int) {
		for i := 0; i < n; i++ {
			must(ns.AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("memory number %d about the deploy", i)}))(t)
		}
	}
	add(40)
	first := must(ns.Compact())(t) // a snapshot at 41; nothing is old enough to drop yet
	if first.SegmentsDropped != 0 || first.OldestSeq != 0 {
		t.Fatalf("first compaction: %+v", first)
	}
	add(40)
	want := dump(t, ns)
	atBase := dumpReader(t, must(ns.Read(AsOf{Seq: ptr(first.SnapshotSeq)}))(t))

	states := crashStates(t, dir, func() {
		res := must(ns.Compact())(t)
		if res.SegmentsDropped < 2 || res.OldestSeq != first.SnapshotSeq {
			t.Fatalf("second compaction: %+v", res)
		}
	})
	for _, step := range []string{"rotated#1", "snapshot-written#1", "snapshot-in-place#1", "compaction-start#1", "segment-dropped#1", "segment-dropped#2"} {
		if states[step] == "" {
			t.Fatalf("no crash state captured at %s (have %v)", step, mapKeys(states))
		}
	}
	e.Close()

	for step, d := range states {
		t.Run(step, func(t *testing.T) {
			o := opts
			o.Dir = d
			e := open(t, o)
			ns := e.Namespace("agent")
			if got := dump(t, ns); got != want {
				t.Fatalf("after a crash at %s the state differs\n--- want ---\n%s\n--- got ---\n%s", step, want, got)
			}
			// The base is still readable however far compaction got.
			if got := dumpReader(t, must(ns.Read(AsOf{Seq: ptr(first.SnapshotSeq)}))(t)); got != atBase {
				t.Fatalf("after a crash at %s the base reads differently", step)
			}
			// And compacting again finishes the job.
			res := must(ns.Compact())(t)
			if res.OldestSeq != first.SnapshotSeq {
				t.Fatalf("compaction after a crash at %s: %+v", step, res)
			}
			if got := dump(t, ns); got != want {
				t.Fatalf("after compacting again the state differs")
			}
			entries := must(os.ReadDir(filepath.Join(d, "namespaces", "agent")))(t)
			for _, en := range entries {
				if strings.HasSuffix(en.Name(), tmpSuffix) {
					t.Fatalf("leftover temporary file %s", en.Name())
				}
			}
		})
	}
}

func mapKeys[V any](m map[string]V) []string { return sortedKeys(m) }

// Reading history that compaction removed is an error that says where
// history now starts; it is never an answer built from part of the history.
func TestReadsBeforeTheHorizon(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	clock := newClock()
	opts.Now = clock.Now
	opts.SnapshotEvery = -1
	opts.RetainRecords = 10
	e := open(t, opts)
	ns := e.Namespace("agent")
	for i := 0; i < 30; i++ {
		must(ns.AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("note %d", i)}))(t)
	}
	created := statsOf(t, must(ns.Read(AsOf{Seq: ptr(uint64(1))}))(t)).UpdatedAt
	base := must(ns.Compact())(t).SnapshotSeq
	for i := 0; i < 30; i++ {
		must(ns.AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("more %d", i)}))(t)
	}
	before := dumpReader(t, must(ns.Read(AsOf{Seq: ptr(base + 5)}))(t))
	pageBefore := must(ns.ReadLog(base, 3))(t)
	res := must(ns.Compact())(t)
	if res.OldestSeq != base || res.OldestTime == nil || res.SegmentsDropped == 0 {
		t.Fatalf("compaction: %+v", res)
	}

	check := func(e *Engine) {
		t.Helper()
		ns := e.Namespace("agent")
		st := statsOf(t, reader(t, ns))
		if st.OldestSeq != base || st.OldestTime == nil || !st.OldestTime.Equal(*res.OldestTime) {
			t.Fatalf("stats: %+v", st)
		}

		_, err := ns.Read(AsOf{Seq: ptr(base - 1)})
		wantCode(t, err, CodeInvalidArgument)
		if d := AsError(err).Details; d["oldest_seq"] != base || d["oldest_time"] == nil ||
			!strings.Contains(err.Error(), "compaction") || !strings.Contains(err.Error(), "last 10 records") {
			t.Fatalf("error before the horizon: %v %v", err, d)
		}
		_, err = ns.Read(AsOf{Time: ptr(res.OldestTime.Add(-time.Nanosecond))})
		wantCode(t, err, CodeInvalidArgument)

		// Before the first write, the namespace was empty: that is still known.
		early := must(ns.Read(AsOf{Time: ptr(created.Add(-time.Hour))}))(t)
		if st := statsOf(t, early); st.Exists || st.Memories != 0 {
			t.Fatalf("before the first write: %+v", st)
		}
		// At and after the horizon, reads are what they were.
		must(ns.Read(AsOf{Seq: ptr(base)}))(t)
		must(ns.Read(AsOf{Time: res.OldestTime}))(t)
		if got := dumpReader(t, must(ns.Read(AsOf{Seq: ptr(base + 5)}))(t)); got != before {
			t.Fatalf("as of seq %d after compaction\n--- before ---\n%s\n--- after ---\n%s", base+5, before, got)
		}

		// The change feed says where it now starts instead of skipping.
		_, err = ns.ReadLog(3, 10)
		wantCode(t, err, CodeInvalidArgument)
		if d := AsError(err).Details; d["oldest_seq"] != base+1 {
			t.Fatalf("log_read before the horizon: %v %v", err, d)
		}
		_, err = ns.ReadLog(base-1, 10)
		wantCode(t, err, CodeInvalidArgument)
		page := must(ns.ReadLog(base, 3))(t)
		a, _ := json.Marshal(page.Records)
		b, _ := json.Marshal(pageBefore.Records)
		if !bytes.Equal(a, b) {
			t.Fatalf("log_read from the horizon changed:\n%s\n%s", a, b)
		}
	}
	check(e)
	e.Close()
	check(open(t, opts)) // the horizon survives a restart
}

// Without retention settings nothing is ever dropped: reads reach back to the
// first record however many snapshots were written.
func TestDefaultRetentionKeepsEverything(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SnapshotEvery = 5
	opts.SegmentSize = 1024
	e := open(t, opts)
	ns := e.Namespace("agent")
	for i := 0; i < 60; i++ {
		must(ns.AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("note %d", i)}))(t)
	}
	res := must(ns.Compact())(t)
	if res.SegmentsDropped != 0 || res.OldestSeq != 0 {
		t.Fatalf("compaction without retention: %+v", res)
	}
	e.Close()
	e = open(t, opts)
	ns = e.Namespace("agent")
	if st := statsOf(t, must(ns.Read(AsOf{Seq: ptr(uint64(2))}))(t)); st.Memories != 1 {
		t.Fatalf("as of seq 2: %+v", st)
	}
	if page := must(ns.ReadLog(0, 5))(t); len(page.Records) != 5 || page.Records[0].Seq != 1 {
		t.Fatalf("log from the start: %+v", page)
	}
	if n := len(must(listSnapshots(filepath.Join(dir, "namespaces", "agent")))(t)); n > 2 {
		t.Fatalf("%d snapshots kept, want at most 2", n)
	}
}

// Deleted data is physically gone from Holdfast's files once compaction has
// passed it, and not before.
func TestDeletedDataIsPhysicallyRemoved(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SnapshotEvery = -1
	opts.RetainRecords = 5
	e := open(t, opts)
	ns := e.Namespace("agent")
	nsDir := filepath.Join(dir, "namespaces", "agent")

	const memSecret, docSecret = "SECRET-MEMORY-7f3a", "SECRET-DOCUMENT-91bc"
	m := must(ns.AddMemory(ctx, MemoryInput{Content: "the password is " + memSecret}))(t)
	for i := 0; i < 3; i++ {
		must(ns.PutState(ctx, StatePut{Key: "creds", Value: json.RawMessage(fmt.Sprintf(`"%s-%d"`, docSecret, i))}))(t)
	}
	must(ns.Compact())(t) // a snapshot that holds both
	must(ns.DeleteMemory(ctx, m.ID))(t)
	must(ns.DeleteState(ctx, "", "creds", nil))(t)
	if hist := must(reader(t, ns).StateHistory("default", "creds", 0))(t); len(hist) != 1 || !hist[0].Deleted {
		t.Fatalf("history after delete: %+v", hist)
	}
	for _, secret := range []string{memSecret, docSecret} {
		if len(filesContaining(t, nsDir, secret)) == 0 {
			t.Fatalf("%s is not on disk before compaction; the test proves nothing", secret)
		}
	}

	// Compaction can only drop history once it is older than the retention
	// bound, so write past it and compact twice: once to make a snapshot
	// without the secrets, once more to make it the base.
	for round := 0; round < 2; round++ {
		for i := 0; i < 10; i++ {
			must(ns.AppendEvent(ctx, EventInput{Type: "tick"}))(t)
		}
		must(ns.Compact())(t)
	}
	for _, secret := range []string{memSecret, docSecret} {
		if files := filesContaining(t, nsDir, secret); len(files) != 0 {
			t.Fatalf("%s is still on disk after compaction, in %v", secret, files)
		}
	}
	// What is left still opens, without them.
	e.Close()
	e = open(t, opts)
	if st := statsOf(t, reader(t, e.Namespace("agent"))); st.Memories != 0 || st.StateDocs != 0 || st.Events != 20 {
		t.Fatalf("after compaction and restart: %+v", st)
	}

	// Deleting a namespace removes its directory at once.
	must(e.DeleteNamespace(ctx, "agent"))(t)
	if _, err := os.Stat(nsDir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("namespace directory still exists: %v", err)
	}
	if files := filesContaining(t, dir, "tick"); len(files) != 0 {
		t.Fatalf("the deleted namespace's data is still on disk in %v", files)
	}
}

// Once compaction has dropped the start of the log, the base snapshot is the
// only copy of that history. If it is lost, the namespace opens from a newer
// snapshot if there is one, and otherwise refuses to open; it never
// pretends the history starts where the log does.
func TestLostBaseSnapshot(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SnapshotEvery = -1
	opts.RetainRecords = 10
	opts.SegmentSize = 1024
	e := open(t, opts)
	ns := e.Namespace("agent")
	add := func(n int) {
		for i := 0; i < n; i++ {
			must(ns.AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("note %d", i)}))(t)
		}
	}
	add(20)
	base := must(ns.Compact())(t).SnapshotSeq
	add(20)
	newer := must(ns.Compact())(t).SnapshotSeq
	want := dump(t, ns)
	e.Close()
	nsDir := filepath.Join(dir, "namespaces", "agent")
	basePath := filepath.Join(nsDir, snapName(base))

	damaged := t.TempDir()
	copyDir(t, dir, damaged)
	if err := os.WriteFile(filepath.Join(damaged, "namespaces", "agent", snapName(base)), []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	o := opts
	o.Dir = damaged
	e = open(t, o)
	if got := dump(t, e.Namespace("agent")); got != want {
		t.Fatalf("opened from the newer snapshot, the state differs")
	}
	if st := statsOf(t, reader(t, e.Namespace("agent"))); st.OldestSeq != newer {
		t.Fatalf("the horizon is %d, want the newer snapshot at %d", st.OldestSeq, newer)
	}
	e.Close()

	// With no usable snapshot at all the namespace does not open, and the
	// files are left as they are.
	for _, s := range must(listSnapshots(nsDir))(t) {
		if s.path != basePath {
			os.Remove(s.path)
		}
	}
	if err := os.WriteFile(basePath, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	e = open(t, opts)
	_, err := e.Namespace("agent").Read(AsOf{})
	wantCode(t, err, CodeFailedPrecondition)
	if !strings.Contains(err.Error(), "compacted") {
		t.Fatalf("error: %v", err)
	}
	if b, _ := os.ReadFile(basePath); string(b) != "garbage" {
		t.Fatal("the unusable base snapshot was removed")
	}
}

// Writes go on while a snapshot is taken in the background, and nothing is
// lost or applied twice.
func TestBackgroundSnapshotsUnderLoad(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SnapshotEvery = 7
	opts.RetainRecords = 15
	opts.SegmentSize = 1024
	e := open(t, opts)
	ns := e.Namespace("agent")
	var wg sync.WaitGroup
	for w := 0; w < 4; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				if _, err := ns.AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("writer %d note %d", w, i)}); err != nil {
					t.Error(err)
					return
				}
				if i%10 == 0 {
					if _, err := ns.Read(AsOf{Seq: ptr(uint64(150))}); err != nil && CodeOf(err) != CodeInvalidArgument {
						t.Error(err)
					}
				}
			}
		}(w)
	}
	wg.Wait()
	want := dump(t, ns)
	e.Close()
	e = open(t, opts)
	if got := dump(t, e.Namespace("agent")); got != want {
		t.Fatalf("state after restart differs")
	}
	if st := statsOf(t, reader(t, e.Namespace("agent"))); st.Memories != 200 || st.OldestSeq == 0 {
		t.Fatalf("stats: %+v", st)
	}
}
