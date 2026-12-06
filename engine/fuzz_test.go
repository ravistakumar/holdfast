package engine

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/ravistakumar/holdfast/internal/vector"
	"github.com/ravistakumar/holdfast/internal/wal"
)

// The data directory is trusted (anyone who can write it can change the
// data anyway), but a damaged or hostile file must still never crash the
// process, hang it, or make it allocate without bound: it must be refused
// with an error. These fuzz targets check that for the two things read from
// disk, log records and snapshots.
//
//	go test -run '^$' -fuzz FuzzReplayRecord -fuzztime 60s ./engine/

// seedNamespace writes a small history covering every kind of record and
// returns its directory.
func seedNamespace(tb testing.TB) string {
	tb.Helper()
	dir := tb.TempDir()
	e, err := Open(testOptions(dir))
	if err != nil {
		tb.Fatal(err)
	}
	ns := e.Namespace("fuzz")
	check := func(err error) {
		if err != nil {
			tb.Fatal(err)
		}
	}
	m, err := ns.AddMemory(ctx, MemoryInput{Content: "Ada prefers Go", Kind: "preference",
		Metadata: map[string]any{"p": 2}, Entities: []EntityRef{{Type: "person", Name: "Ada"}}})
	check(err)
	_, err = ns.UpdateMemory(ctx, MemoryPatch{ID: m.ID, Content: ptr("Ada prefers Go and Rust")})
	check(err)
	doc, err := ns.PutState(ctx, StatePut{Collection: "tasks", Key: "t", Value: json.RawMessage(`{"step":1}`)})
	check(err)
	_, err = ns.PutState(ctx, StatePut{Collection: "tasks", Key: "t", Value: json.RawMessage(`{"step":2}`), Merge: true, IfVersion: &doc.Version})
	check(err)
	_, err = ns.AppendEvent(ctx, EventInput{Type: "tool_call", Tool: "x", Payload: json.RawMessage(`{"a":1}`)})
	check(err)
	ada, err := ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Ada Lovelace"})
	check(err)
	r, err := ns.Read(AsOf{})
	check(err)
	other, err := r.GetEntity(EntityRef{Type: "person", Name: "Ada"})
	check(err)
	_, err = ns.MergeEntities(ctx, ada.Entity.ID, other.ID)
	check(err)
	_, err = ns.DeleteState(ctx, "tasks", "t", nil)
	check(err)
	_, err = ns.DeleteMemory(ctx, m.ID)
	check(err)
	check(e.Close())
	return filepath.Join(dir, "namespaces", "fuzz")
}

// logPayloads returns the records of the namespace log in dir.
func logPayloads(tb testing.TB, dir string) [][]byte {
	tb.Helper()
	log, err := wal.Open(dir, wal.Options{Sync: wal.SyncNever})
	if err != nil {
		tb.Fatal(err)
	}
	defer log.Close()
	var out [][]byte
	if err := log.Read(0, math.MaxInt, func(_ uint64, p []byte) error {
		out = append(out, append([]byte(nil), p...))
		return nil
	}); err != nil {
		tb.Fatal(err)
	}
	return out
}

// FuzzReplayRecord applies a valid history and then one arbitrary record, as
// replay does with whatever it finds in a log: it may be refused, never
// panic.
func FuzzReplayRecord(f *testing.F) {
	history := logPayloads(f, seedNamespace(f))
	for _, p := range history {
		f.Add(p)
	}
	f.Fuzz(func(t *testing.T, payload []byte) {
		st := newState(defaultStateHistory)
		for i, p := range history[:len(history)/2] {
			var rec Record
			if err := json.Unmarshal(p, &rec); err != nil {
				t.Fatalf("seed record %d: %v", i, err)
			}
			if err := st.apply(&rec); err != nil {
				t.Fatalf("seed record %d: %v", i, err)
			}
		}
		var rec Record
		if json.Unmarshal(payload, &rec) != nil {
			return
		}
		st.apply(&rec) // an error is fine; a panic is not
	})
}

// frameSnapshot wraps body as a snapshot file whose checksum and item count
// are right, so that the fuzzer reaches the decoder instead of stopping at
// the checksum.
func frameSnapshot(body []byte) []byte {
	if len(body) == 0 || body[len(body)-1] != '\n' {
		body = append(append([]byte(nil), body...), '\n')
	}
	data := append([]byte(snapMagic), body...)
	items := bytes.Count(body, []byte{'\n'}) - 1 // the first line is the header
	sum := sha256.Sum256(data)
	return append(data, fmt.Sprintf(`{"end":{"items":%d,"sha256":%q}}`+"\n", items, hex.EncodeToString(sum[:]))...)
}

// FuzzDecodeSnapshot decodes arbitrary snapshot contents: a damaged or
// crafted snapshot is refused (and the namespace rebuilt from the log),
// never a crash.
func FuzzDecodeSnapshot(f *testing.F) {
	dir := seedNamespace(f)
	snaps, err := listSnapshots(dir)
	if err != nil || len(snaps) == 0 {
		f.Fatalf("no snapshot to seed from: %v", err)
	}
	data, err := os.ReadFile(snaps[len(snaps)-1].path)
	if err != nil {
		f.Fatal(err)
	}
	cut := bytes.LastIndexByte(data[:len(data)-1], '\n')
	f.Add(data[len(snapMagic) : cut+1])
	f.Add([]byte(`{"format":1,"seq":1,"history_cap":16,"dims":3}` + "\n"))
	f.Fuzz(func(t *testing.T, body []byte) {
		decodeSnapshot(frameSnapshot(body), defaultStateHistory, vector.Config{})
	})
}
