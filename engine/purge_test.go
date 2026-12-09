package engine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ravistakumar/holdfast/internal/wal"
)

// secret is the value the purge tests store and then purge. No file in the
// data directory may contain it once a purge has finished.
const secret = "SECRET-ZEBRA-7731"

// purged is what the purge tests write: one item of each kind carrying secret,
// in several versions, among items that must survive. It returns the targets
// and the sequence number at which every target still held secret.
type purged struct {
	targets []PurgeTarget
	memory  string
	event   string
	entity  string
	keep    string // a memory that is not purged
	at      uint64 // every target holds secret as of this seq
}

func purgeWorkload(t *testing.T, ns *Namespace) purged {
	t.Helper()
	m := must(ns.AddMemory(ctx, MemoryInput{Content: "the vault code is " + secret, Kind: "fact",
		Metadata: map[string]any{"note": secret}, Entities: []EntityRef{{Type: "person", Name: "Zed"}}}))(t)
	must(ns.UpdateMemory(ctx, MemoryPatch{ID: m.ID, Content: ptr("the vault code is still " + secret)}))(t)
	keep := must(ns.AddMemory(ctx, MemoryInput{Content: "the vault is in the basement", Entities: []EntityRef{{Type: "person", Name: "Zed"}}}))(t)

	must(ns.PutState(ctx, StatePut{Collection: "secrets", Key: "vault", Value: json.RawMessage(`{"code":"` + secret + `"}`)}))(t)
	must(ns.PutState(ctx, StatePut{Collection: "secrets", Key: "vault", Value: json.RawMessage(`{"code":"` + secret + `","v":2}`)}))(t)
	must(ns.PutState(ctx, StatePut{Collection: "secrets", Key: "other", Value: json.RawMessage(`"kept"`)}))(t)

	ev := must(ns.AppendEvent(ctx, EventInput{Type: "message", Actor: "user", Session: "s1",
		Payload: json.RawMessage(`{"text":"my code is ` + secret + `"}`)}))(t)
	must(ns.AppendEvent(ctx, EventInput{Type: "message", Session: "s1", Payload: json.RawMessage(`{"text":"kept"}`)}))(t)

	zed := must(reader(t, ns).GetEntity(EntityRef{Type: "person", Name: "Zed"}))(t)
	must(ns.UpdateEntity(ctx, EntityPatch{ID: zed.ID, AddAliases: []string{secret}, Attributes: map[string]any{"pin": secret}}))(t)
	dup := must(ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Zedediah"}))(t)
	must(ns.MergeEntities(ctx, dup.Entity.ID, zed.ID))(t)

	at := statsOf(t, reader(t, ns)).Seq
	return purged{
		targets: []PurgeTarget{{MemoryID: m.ID}, {Collection: "secrets", Key: "vault"}, {EventID: ev.ID}, {EntityID: zed.ID}, {EntityID: dup.Entity.ID}},
		memory:  m.ID, event: ev.ID, entity: zed.ID, keep: keep.ID, at: at,
	}
}

// checkPurgedAt checks that a reader of a point before the purge shows each
// target as a stub, and the rest as it was.
func checkPurgedAt(t *testing.T, r *Reader, p purged) {
	t.Helper()
	m := must(r.GetMemory(p.memory, false))(t)
	if !m.Purged || m.Content != "" || m.Metadata != nil || m.Kind != "" || len(m.Entities) != 0 {
		t.Fatalf("memory before the purge: %+v", m)
	}
	d := must(r.GetState("secrets", "vault"))(t)
	if !d.Purged || string(d.Value) != "null" || d.Version != 2 {
		t.Fatalf("state before the purge: %+v", d)
	}
	for _, v := range must(r.StateHistory("secrets", "vault", 0))(t) {
		if !v.Purged || string(v.Value) != "null" {
			t.Fatalf("state history before the purge: %+v", v)
		}
	}
	ev := must(r.GetEvent(p.event))(t)
	if !ev.Purged || ev.Payload != nil || ev.Actor != "" || ev.Session != "" || ev.Type != "message" {
		t.Fatalf("event before the purge: %+v", ev)
	}
	ent := must(r.GetEntity(EntityRef{ID: p.entity}))(t)
	if !ent.Purged || ent.Name != "" || ent.Aliases != nil || ent.Attributes != nil {
		t.Fatalf("entity before the purge: %+v", ent)
	}
	if _, err := r.GetEntity(EntityRef{Type: "person", Name: secret}); CodeOf(err) != CodeNotFound {
		t.Fatalf("a purged entity's alias still resolves: %v", err)
	}
	if k := must(r.GetMemory(p.keep, false))(t); k.Purged || k.Content != "the vault is in the basement" {
		t.Fatalf("a memory that was not purged changed: %+v", k)
	}
	if o := must(r.GetState("secrets", "other"))(t); o.Purged || string(o.Value) != `"kept"` {
		t.Fatalf("a document that was not purged changed: %+v", o)
	}
}

// auditLog reads the whole log and returns the record at seq and how many
// records are purge stubs.
func auditLog(t *testing.T, ns *Namespace, seq uint64) (*Record, int) {
	t.Helper()
	var found *Record
	stubs := 0
	for after := uint64(0); ; {
		page := must(ns.ReadLog(after, 100))(t)
		for i, rec := range page.Records {
			if rec.Seq == seq && rec.Op == OpHistoryPurge {
				found = &page.Records[i]
			}
			if strings.Contains(string(rec.Data), `"purged":true`) {
				stubs++
			}
		}
		if page.NextSeq == page.LastSeq {
			return found, stubs
		}
		after = page.NextSeq
	}
}

func checkNoSecret(t *testing.T, dir string) {
	t.Helper()
	if found := filesContaining(t, dir, secret); len(found) > 0 {
		t.Fatalf("the purged value is still in %v", found)
	}
}

// A purge removes every copy of the values it names: from the log, the
// snapshots, the .torn files, the time-travel cache and memory, and leaves
// the history around them readable.
func TestPurgeRemovesEveryCopy(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SegmentSize = 2048
	opts.SnapshotEvery = -1
	e := open(t, opts)
	ns := e.Namespace("agent")
	workload(t, ns)
	p := purgeWorkload(t, ns)
	must(ns.Compact())(t) // a snapshot that holds the secret
	must(ns.AddMemory(ctx, MemoryInput{Content: "written between the snapshot and the purge"}))(t)

	// A cached view of the past holds the secret too.
	past := must(ns.Read(AsOf{Seq: ptr(p.at)}))(t)
	if m := must(past.GetMemory(p.memory, false))(t); !strings.Contains(m.Content, secret) {
		t.Fatalf("before the purge: %+v", m)
	}
	nsDir := filepath.Join(dir, "namespaces", "agent")
	if err := os.WriteFile(filepath.Join(nsDir, "00000000000000000000.wal.torn-1"), []byte(secret), 0o644); err != nil {
		t.Fatal(err)
	}
	if found := filesContaining(t, dir, secret); len(found) < 3 {
		t.Fatalf("the secret should be in segments, a snapshot and a .torn file: %v", found)
	}

	purgesBefore := statsOf(t, reader(t, ns)).Purges
	_, stubsBefore := auditLog(t, ns, 0)
	res := must(ns.Purge(ctx, PurgeInput{Targets: p.targets, Reason: "erasure-request-42"}))(t)
	if res.RecordsRedacted < 8 || res.SegmentsRewritten < 1 || res.SnapshotsRewritten != 1 || res.TornFilesDeleted != 1 {
		t.Fatalf("purge result: %+v", res)
	}
	checkNoSecret(t, dir)

	// The past reads as purged, also through a reader opened before.
	checkPurgedAt(t, must(ns.Read(AsOf{Seq: ptr(p.at)}))(t), p)

	// The present: the memory and the document are deleted, the event and
	// the entity are stubs, and nothing else changed.
	now := reader(t, ns)
	_, err := now.GetMemory(p.memory, false)
	wantCode(t, err, CodeNotFound)
	_, err = now.GetState("secrets", "vault")
	wantCode(t, err, CodeNotFound)
	if ev := must(now.GetEvent(p.event))(t); !ev.Purged || ev.Payload != nil {
		t.Fatalf("event now: %+v", ev)
	}
	if ent := must(now.GetEntity(EntityRef{ID: p.entity}))(t); !ent.Purged || ent.Name != "" {
		t.Fatalf("entity now: %+v", ent)
	}
	for _, h := range must(now.SearchMemories(ctx, MemoryQuery{Query: secret, Limit: 100}))(t).Memories {
		if strings.Contains(h.Content, secret) {
			t.Fatalf("search still finds the secret: %+v", h)
		}
	}
	if st := statsOf(t, now); st.Purges != purgesBefore+1 || st.Seq != res.Seq {
		t.Fatalf("stats: %+v", st)
	}

	// The log is the audit trail: the purge record names the targets and the
	// reason, and the records it redacted say so.
	purgeRec, stubs := auditLog(t, ns, res.Seq)
	if purgeRec == nil || !strings.Contains(string(purgeRec.Data), "erasure-request-42") {
		t.Fatalf("purge record: %+v", purgeRec)
	}
	if stubs-stubsBefore != res.RecordsRedacted {
		t.Fatalf("%d new stubs in the log, the purge redacted %d", stubs-stubsBefore, res.RecordsRedacted)
	}
	if _, err := os.Stat(filepath.Join(nsDir, purgeMarker)); !os.IsNotExist(err) {
		t.Fatalf("the marker is still there: %v", err)
	}

	// After a restart nothing comes back.
	live := dump(t, ns)
	e.Close()
	e = open(t, opts)
	if got := dump(t, e.Namespace("agent")); got != live {
		t.Fatalf("after a restart the state differs\n--- live ---\n%s\n--- reopened ---\n%s", live, got)
	}
	checkPurgedAt(t, must(e.Namespace("agent").Read(AsOf{Seq: ptr(p.at)}))(t), p)
	checkNoSecret(t, dir)

	// A second purge of the same targets finds only stubs and is harmless.
	again := must(e.Namespace("agent").Purge(ctx, PurgeInput{Targets: p.targets, Reason: "again"}))(t)
	if again.RecordsRedacted != 0 {
		t.Fatalf("purging again redacted %d records", again.RecordsRedacted)
	}
}

// State after a purge is exactly what replaying the redacted log gives,
// from a snapshot or from the first record, now and at every past point.
func TestPurgeReplaysToTheSameState(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SegmentSize = 4096
	opts.SnapshotEvery = 10
	e := open(t, opts)
	ns := e.Namespace("agent")
	workload(t, ns)
	p := purgeWorkload(t, ns)
	must(ns.Purge(ctx, PurgeInput{Targets: p.targets, Reason: "test"}))(t)
	// After the purge: the same key written again, and more of everything.
	must(ns.PutState(ctx, StatePut{Collection: "secrets", Key: "vault", Value: json.RawMessage(`"rotated"`)}))(t)
	must(ns.AppendEvent(ctx, EventInput{Type: "note"}))(t)
	must(ns.UpdateEntity(ctx, EntityPatch{ID: p.entity, AddAliases: []string{"Z"}}))(t)
	must(ns.AddMemory(ctx, MemoryInput{Content: "after the purge", Entities: []EntityRef{{ID: p.entity}}}))(t)

	head := statsOf(t, reader(t, ns)).Seq
	points := []uint64{3, p.at - 4, p.at, p.at + 2, head - 1}
	view := func(e *Engine) []string {
		var out []string
		for _, seq := range points {
			out = append(out, dumpReader(t, must(e.Namespace("agent").Read(AsOf{Seq: ptr(seq)}))(t)))
		}
		return out
	}
	live, liveImage, livePast := dump(t, ns), stateImage(t, e, "agent"), view(e)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	check := func(how string, o Options) {
		t.Helper()
		e := open(t, o)
		if got := dump(t, e.Namespace("agent")); got != live {
			t.Fatalf("%s: state differs\n--- live ---\n%s\n--- replayed ---\n%s", how, live, got)
		}
		if got := stateImage(t, e, "agent"); got != liveImage {
			t.Fatalf("%s: internal state differs\n--- live ---\n%s\n--- replayed ---\n%s", how, liveImage, got)
		}
		for i, got := range view(e) {
			if got != livePast[i] {
				t.Fatalf("%s: as of seq %d the state differs\n--- live ---\n%s\n--- replayed ---\n%s", how, points[i], livePast[i], got)
			}
		}
		checkPurgedAt(t, must(e.Namespace("agent").Read(AsOf{Seq: ptr(p.at)}))(t), p)
		e.Close()
	}
	check("from the snapshots", opts)
	noSnapshots := opts
	noSnapshots.SnapshotEvery = -1
	for _, s := range must(listSnapshots(filepath.Join(dir, "namespaces", "agent")))(t) {
		os.Remove(s.path)
	}
	check("from the first record", noSnapshots)
	checkNoSecret(t, dir)
}

// A purge refuses what it cannot do, and then writes nothing.
func TestPurgeRefusals(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")
	_, err := ns.Purge(ctx, PurgeInput{Targets: []PurgeTarget{{MemoryID: "mem_x"}}, Reason: "r"})
	wantCode(t, err, CodeNotFound)

	m := must(ns.AddMemory(ctx, MemoryInput{Content: "x"}))(t)
	seq := statsOf(t, reader(t, ns)).Seq
	for _, c := range []struct {
		in   PurgeInput
		code Code
	}{
		{PurgeInput{Reason: "r"}, CodeInvalidArgument},
		{PurgeInput{Targets: []PurgeTarget{{MemoryID: m.ID}}}, CodeInvalidArgument},
		{PurgeInput{Targets: []PurgeTarget{{MemoryID: m.ID, EventID: "evt_x"}}, Reason: "r"}, CodeInvalidArgument},
		{PurgeInput{Targets: []PurgeTarget{{Collection: "c"}}, Reason: "r"}, CodeInvalidArgument},
		{PurgeInput{Targets: []PurgeTarget{{}}, Reason: "r"}, CodeInvalidArgument},
		{PurgeInput{Targets: []PurgeTarget{{MemoryID: "not an id"}}, Reason: "r"}, CodeInvalidArgument},
		{PurgeInput{Targets: []PurgeTarget{{MemoryID: m.ID}}, Reason: strings.Repeat("r", 300)}, CodeInvalidArgument},
		// One target that never existed refuses the whole purge.
		{PurgeInput{Targets: []PurgeTarget{{MemoryID: m.ID}, {EventID: "evt_nope"}}, Reason: "r"}, CodeNotFound},
		{PurgeInput{Targets: []PurgeTarget{{Key: "nope"}}, Reason: "r"}, CodeNotFound},
	} {
		_, err := ns.Purge(ctx, c.in)
		wantCode(t, err, c.code)
	}
	if got := statsOf(t, reader(t, ns)).Seq; got != seq {
		t.Fatalf("a refused purge wrote something: seq %d, was %d", got, seq)
	}
	if err := func() error {
		_, err := os.Stat(filepath.Join(e.opts.Dir, "namespaces", "agent", purgeMarker))
		return err
	}(); !os.IsNotExist(err) {
		t.Fatalf("a refused purge left its marker: %v", err)
	}
	// A memory that is already deleted can still be purged: its history holds it.
	must(ns.DeleteMemory(ctx, m.ID))(t)
	res := must(ns.Purge(ctx, PurgeInput{Targets: []PurgeTarget{{MemoryID: m.ID}}, Reason: "r"}))(t)
	if res.RecordsRedacted != 1 {
		t.Fatalf("purging a deleted memory: %+v", res)
	}
}

// A merge copies the merged entity's name, aliases and attributes into the
// survivor, and nothing records which of the survivor's values came from
// where. So an entity is purged together with every entity it was merged
// with, or not at all: purging one alone would leave its values in the
// others while the caller believes them gone.
func TestPurgeOfMergedEntities(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")
	dir := filepath.Join(e.opts.Dir, "namespaces", "agent")
	// a is merged into b, then b into c, then c is changed: c's later records
	// carry a's name. d is merged into c on its own. other is unrelated.
	a := must(ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: secret, Attributes: map[string]any{"pin": secret}}))(t).Entity
	b := must(ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Bea"}))(t).Entity
	c := must(ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Cy"}))(t).Entity
	d := must(ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Dee"}))(t).Entity
	other := must(ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Other"}))(t).Entity
	must(ns.MergeEntities(ctx, a.ID, b.ID))(t)
	must(ns.MergeEntities(ctx, b.ID, c.ID))(t)
	must(ns.MergeEntities(ctx, d.ID, c.ID))(t)
	must(ns.UpdateEntity(ctx, EntityPatch{ID: c.ID, AddAliases: []string{"Cyrus"}}))(t)
	at := statsOf(t, reader(t, ns)).Seq

	family := []string{a.ID, b.ID, c.ID, d.ID}
	targets := func(ids ...string) []PurgeTarget {
		out := make([]PurgeTarget, len(ids))
		for i, id := range ids {
			out[i] = PurgeTarget{EntityID: id}
		}
		return out
	}
	// Any part of the family alone, the merged-away entity or the survivor,
	// is refused, and the refusal names what is missing.
	for _, ids := range [][]string{{a.ID}, {c.ID}, {a.ID, b.ID, c.ID}, {b.ID, other.ID}} {
		_, err := ns.Purge(ctx, PurgeInput{Targets: targets(ids...), Reason: "r"})
		wantCode(t, err, CodeFailedPrecondition)
		ee := AsError(err)
		need, _ := ee.Details["required"].([]string)
		for _, id := range family {
			asked := containsString(ids, id)
			if asked == containsString(need, id) || asked == strings.Contains(ee.Message, id) {
				t.Fatalf("purging %v should name exactly the missing entities; %s: %q, required %v", ids, id, ee.Message, need)
			}
		}
	}
	if got := statsOf(t, reader(t, ns)).Seq; got != at {
		t.Fatalf("a refused purge wrote something: seq %d, was %d", got, at)
	}
	// The family is known from the state, not from the merge records, so it
	// is still known when compaction has dropped them.
	compacted := open(t, func() Options {
		o := testOptions(t.TempDir())
		o.SegmentSize, o.SnapshotEvery, o.RetainRecords = 1024, -1, 5
		return o
	}())
	cns := compacted.Namespace("agent")
	x := must(cns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Xan"}))(t).Entity
	y := must(cns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Yul"}))(t).Entity
	must(cns.MergeEntities(ctx, x.ID, y.ID))(t)
	must(cns.Compact())(t)
	for i := 0; i < 40; i++ {
		must(cns.AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("memory %d", i)}))(t)
	}
	must(cns.Compact())(t)
	for page := must(cns.ReadLog(statsOf(t, reader(t, cns)).OldestSeq, 1000))(t); ; {
		for _, rec := range page.Records {
			if rec.Op == OpEntityMerge {
				t.Fatalf("compaction kept the merge at seq %d", rec.Seq)
			}
		}
		if page.NextSeq == page.LastSeq {
			break
		}
		page = must(cns.ReadLog(page.NextSeq, 1000))(t)
	}
	_, err := cns.Purge(ctx, PurgeInput{Targets: targets(x.ID), Reason: "r"})
	wantCode(t, err, CodeFailedPrecondition)
	must(cns.Purge(ctx, PurgeInput{Targets: targets(x.ID, y.ID), Reason: "r"}))(t)

	// The whole family, in any order, with an unrelated entity, goes through.
	must(ns.Purge(ctx, PurgeInput{Targets: targets(d.ID, other.ID, c.ID, a.ID, b.ID), Reason: "r"}))(t)
	checkNoSecret(t, dir)
	for _, r := range []*Reader{reader(t, ns), must(ns.Read(AsOf{Seq: ptr(at)}))(t)} {
		if got, err := r.GetEntity(EntityRef{Type: "person", Name: secret}); err == nil {
			t.Fatalf("the purged name still resolves: %+v", got)
		}
		got := must(r.GetEntity(EntityRef{ID: a.ID}))(t)
		if got.ID != c.ID || !got.Purged || len(got.Aliases) != 0 || got.Attributes != nil {
			t.Fatalf("the survivor after the purge: %+v", got)
		}
	}
	// The namespace reopens to the same state.
	before := dumpReader(t, reader(t, ns))
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e2 := must(Open(e.opts))(t)
	defer e2.Close()
	if after := dumpReader(t, reader(t, e2.Namespace("agent"))); after != before {
		t.Fatalf("replay differs from the live state after purging merged entities:\n%s\n%s", before, after)
	}
}

func containsString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Once compaction has run, the base snapshot is the only copy of the history
// before it. A purge rewrites it instead of deleting it, so the namespace
// still opens and the horizon stays where it was.
func TestPurgeAfterCompaction(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SegmentSize = 2048
	opts.SnapshotEvery = -1
	opts.RetainRecords = 20
	e := open(t, opts)
	ns := e.Namespace("agent")
	m := must(ns.AddMemory(ctx, MemoryInput{Content: "the vault code is " + secret}))(t)
	for i := 0; i < 39; i++ {
		must(ns.AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("memory %d", i)}))(t)
	}
	base := must(ns.Compact())(t).SnapshotSeq
	must(ns.DeleteMemory(ctx, m.ID))(t)
	for i := 0; i < 40; i++ {
		must(ns.AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("more %d", i)}))(t)
	}
	res := must(ns.Compact())(t)
	if res.OldestSeq != base || res.SegmentsDropped == 0 {
		t.Fatalf("compaction: %+v", res)
	}
	// The memory's records are gone from the log; only the base snapshot
	// still holds it.
	if found := filesContaining(t, dir, secret); len(found) != 1 || !strings.HasPrefix(found[0], snapPrefix) {
		t.Fatalf("before the purge the secret is in %v", found)
	}

	pr := must(ns.Purge(ctx, PurgeInput{Targets: []PurgeTarget{{MemoryID: m.ID}}, Reason: "r"}))(t)
	if pr.SnapshotsRewritten == 0 {
		t.Fatalf("purge: %+v", pr)
	}
	checkNoSecret(t, dir)
	if st := statsOf(t, reader(t, ns)); st.OldestSeq != base {
		t.Fatalf("the horizon moved: %+v", st)
	}
	live := dump(t, ns)
	e.Close()
	e = open(t, opts)
	ns = e.Namespace("agent")
	if got := dump(t, ns); got != live {
		t.Fatalf("after a restart the state differs")
	}
	if got := must(must(ns.Read(AsOf{Seq: ptr(base)}))(t).GetMemory(m.ID, false))(t); !got.Purged || got.Content != "" {
		t.Fatalf("at the base: %+v", got)
	}
}

// A crash at any step of a purge leaves a namespace that opens either as if
// the purge never started (before its record was committed) or with the
// purge complete: the next open finishes what the crash interrupted.
func TestCrashWhilePurging(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SegmentSize = 1024 // the values to purge are spread over several segments
	opts.SnapshotEvery = -1
	e := open(t, opts)
	ns := e.Namespace("agent")
	workload(t, ns)
	p := purgeWorkload(t, ns)
	must(ns.Compact())(t)
	must(ns.AddMemory(ctx, MemoryInput{Content: "after the snapshot"}))(t)
	before := dump(t, ns)

	var steps []string
	states := map[string]string{}
	capture := func(step string) {
		key := fmt.Sprintf("%02d-%s", len(steps), step)
		steps = append(steps, key)
		states[key] = filepath.Join(t.TempDir(), "data")
		copyDir(t, dir, states[key])
	}
	crashPoint = capture
	wal.AfterRedactStep = func(step, _ string) { capture("segment-" + step) }
	res, err := ns.Purge(ctx, PurgeInput{Targets: p.targets, Reason: "r"})
	crashPoint, wal.AfterRedactStep = nil, nil
	if err != nil {
		t.Fatal(err)
	}
	if res.SegmentsRewritten < 2 {
		t.Fatalf("the purge rewrote %d segments; the test wants a crash between two", res.SegmentsRewritten)
	}
	after := dump(t, ns)
	atPast := dumpReader(t, must(ns.Read(AsOf{Seq: ptr(p.at)}))(t))
	e.Close()

	want := []string{"purge-marker-written", "purge-committed", "segment-copied", "segment-renamed", "segment-synced",
		"snapshot-written", "snapshot-in-place", "purge-snapshots-done", "purge-torn-deleted", "purge-done"}
	seen := strings.Join(steps, " ")
	for _, w := range want {
		if !strings.Contains(seen, w) {
			t.Fatalf("no crash captured at %s; steps: %v", w, steps)
		}
	}

	for _, step := range steps {
		t.Run(step, func(t *testing.T) {
			o := opts
			o.Dir = states[step]
			e := open(t, o)
			ns := e.Namespace("agent")
			got := dump(t, ns)
			nsDir := filepath.Join(o.Dir, "namespaces", "agent")
			if strings.HasSuffix(step, "purge-marker-written") {
				// The purge record was never written: nothing happened.
				if got != before {
					t.Fatalf("state differs from before the purge\n--- want ---\n%s\n--- got ---\n%s", before, got)
				}
			} else {
				if got != after {
					t.Fatalf("state differs from after the purge\n--- want ---\n%s\n--- got ---\n%s", after, got)
				}
				if past := dumpReader(t, must(ns.Read(AsOf{Seq: ptr(p.at)}))(t)); past != atPast {
					t.Fatalf("the past differs from after the purge\n--- want ---\n%s\n--- got ---\n%s", atPast, past)
				}
				checkNoSecret(t, o.Dir)
			}
			entries := must(os.ReadDir(nsDir))(t)
			for _, en := range entries {
				if en.Name() == purgeMarker || strings.HasSuffix(en.Name(), ".redact.tmp") || strings.HasSuffix(en.Name(), tmpSuffix) {
					t.Fatalf("leftover %s after open", en.Name())
				}
			}
		})
	}
}
