package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravistakumar/holdfast/embed"
	"github.com/ravistakumar/holdfast/internal/vector"
)

// Regression tests for defects found by review. Each one names the property
// that was violated.

// A state built without a history size keeps the default, never zero: with
// zero, every state.put would trim the document's whole history, including
// the version it just wrote. Open defaults the option first, so only a direct
// caller (a snapshot loader, a test) can reach this.
func TestStateWithoutHistorySizeKeepsTheDefault(t *testing.T) {
	for _, n := range []int{0, -1} {
		if got := newState(n).historyCap; got != defaultStateHistory {
			t.Errorf("newState(%d) keeps %d versions, want %d", n, got, defaultStateHistory)
		}
	}
	if got := newState(3).historyCap; got != 3 {
		t.Errorf("newState(3) keeps %d versions", got)
	}
}

// Nothing may reach the log that replay cannot read back. A record that
// encodes but does not decode would make the namespace unopenable for good,
// so such a write has to fail before it is made durable.
func TestWriteThatCannotBeReadBackIsRejected(t *testing.T) {
	dir := t.TempDir()
	e := open(t, testOptions(dir))
	ns := e.Namespace("agent")
	must(ns.PutState(ctx, StatePut{Key: "before", Value: json.RawMessage(`1`)}))(t)

	// A number that encodes as JSON but does not fit the type it is read
	// back into. Only a Go caller can produce this.
	_, err := ns.AddMemory(ctx, MemoryInput{Content: "x", Metadata: map[string]any{"n": json.Number("1e999")}})
	wantCode(t, err, CodeInvalidArgument)
	_, err = ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Ada", Attributes: map[string]any{"n": json.Number("1e999")}})
	wantCode(t, err, CodeInvalidArgument)

	// Values nested deeper than any decoder accepts.
	deep := func(levels int) json.RawMessage {
		return json.RawMessage(strings.Repeat("[", levels) + strings.Repeat("]", levels))
	}
	for _, levels := range []int{MaxNesting + 1, 9999, 20000} {
		_, err = ns.PutState(ctx, StatePut{Key: "deep", Value: deep(levels)})
		wantCode(t, err, CodeInvalidArgument)
		if !strings.Contains(err.Error(), "nested") {
			t.Fatalf("%d levels: the error does not say what is wrong: %v", levels, err)
		}
		_, err = ns.AppendEvent(ctx, EventInput{Type: "note", Payload: deep(levels)})
		wantCode(t, err, CodeInvalidArgument)
	}
	nested := map[string]any{}
	for cur, i := nested, 0; i < MaxNesting+5; i++ {
		next := map[string]any{}
		cur["k"] = next
		cur = next
	}
	_, err = ns.AddMemory(ctx, MemoryInput{Content: "x", Metadata: nested})
	wantCode(t, err, CodeInvalidArgument)
	// The limit itself is allowed, and brackets inside strings do not count.
	must(ns.PutState(ctx, StatePut{Key: "deep", Value: deep(MaxNesting)}))(t)
	must(ns.PutState(ctx, StatePut{Key: "text", Value: json.RawMessage(`"` + strings.Repeat("[", 500) + `"`)}))(t)

	// The namespace is unharmed: it still takes writes, and it still opens.
	must(ns.PutState(ctx, StatePut{Key: "after", Value: json.RawMessage(`2`)}))(t)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e2 := open(t, testOptions(dir))
	st := must(reader(t, e2.Namespace("agent")).Stats())(t)
	if st.StateDocs != 4 || st.Memories != 0 || st.Entities != 0 {
		t.Fatalf("after restart: %+v", st)
	}
}

// Damage to a stored record is reported, not silently cut out of the log
// together with everything written after it.
func TestDamagedLogIsReportedNotTruncated(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.Sync = SyncAlways
	e := open(t, opts)
	ns := e.Namespace("agent")
	for i := 0; i < 12; i++ {
		must(ns.PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`"value"`)}))(t)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	segs, _ := filepath.Glob(filepath.Join(dir, "namespaces", "agent", "*.wal"))
	data, _ := os.ReadFile(segs[0])
	at := bytes.Index(data, []byte(`"version":3`))
	if at < 0 {
		t.Fatal("could not find the third record")
	}
	data[at+1] ^= 0x01
	if err := os.WriteFile(segs[0], data, 0o644); err != nil {
		t.Fatal(err)
	}

	e2 := open(t, opts)
	_, err := e2.Namespace("agent").Read(AsOf{})
	wantCode(t, err, CodeFailedPrecondition)
	for _, want := range []string{"agent", "backup", segs[0]} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the error does not mention %q: %v", want, err)
		}
	}
	_, err = e2.Namespace("agent").PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`1`)})
	wantCode(t, err, CodeFailedPrecondition)
	if after, _ := os.ReadFile(segs[0]); !bytes.Equal(after, data) {
		t.Fatal("the damaged log was modified")
	}
	// Other namespaces are unaffected.
	must(e2.Namespace("other").PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`1`)}))(t)
}

// A reader created for an explicit point keeps reading that point, even when
// the point was the latest write at the time and more writes follow.
func TestExplicitAsOfIsPinned(t *testing.T) {
	opts := testOptions(t.TempDir())
	clock := newClock()
	opts.Now = clock.Now
	e := open(t, opts)
	ns := e.Namespace("agent")
	v1 := must(ns.PutState(ctx, StatePut{Key: "plan", Value: json.RawMessage(`"v1"`)}))(t)

	bySeq := must(ns.Read(AsOf{Seq: ptr(v1.Seq)}))(t)
	byTime := must(ns.Read(AsOf{Time: ptr(v1.UpdatedAt)}))(t)
	live := must(ns.Read(AsOf{}))(t)

	must(ns.PutState(ctx, StatePut{Key: "plan", Value: json.RawMessage(`"v2"`)}))(t)
	must(ns.AddMemory(ctx, MemoryInput{Content: "written later"}))(t)

	for name, r := range map[string]*Reader{"as_of_seq": bySeq, "as_of": byTime} {
		doc := must(r.GetState("", "plan"))(t)
		if string(doc.Value) != `"v1"` || doc.Version != 1 {
			t.Errorf("%s reader sees %s (version %d), want the value it was pinned to", name, doc.Value, doc.Version)
		}
		if st := must(r.Stats())(t); st.Seq != v1.Seq || st.Memories != 0 {
			t.Errorf("%s reader sees seq %d with %d memories, want seq %d", name, st.Seq, st.Memories, v1.Seq)
		}
		bundle := must(r.Context(ctx, ContextQuery{Query: "written later"}))(t)
		if bundle.Seq != v1.Seq || len(bundle.Memories) != 0 {
			t.Errorf("%s context is at seq %d with %d memories", name, bundle.Seq, len(bundle.Memories))
		}
	}
	if doc := must(live.GetState("", "plan"))(t); string(doc.Value) != `"v2"` {
		t.Errorf("a reader without as_of sees %s, want the latest value", doc.Value)
	}
}

// hookEmbedder runs a callback during chosen Embed calls, to interleave
// writes with an operation that is waiting for the embedder.
type hookEmbedder struct {
	embed.Embedder
	id    string
	mu    sync.Mutex
	calls int
	hook  func(call int)
}

func (h *hookEmbedder) ID() string { return h.id }

func (h *hookEmbedder) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	h.mu.Lock()
	h.calls++
	call, hook := h.calls, h.hook
	h.mu.Unlock()
	if hook != nil {
		hook(call)
	}
	return h.Embedder.Embed(ctx, texts)
}

// Re-embedding must leave no memory without a vector, including memories
// that were changed while it ran.
func TestReembedCoversMemoriesChangedMeanwhile(t *testing.T) {
	dir := t.TempDir()
	e := open(t, testOptions(dir))
	ns := e.Namespace("agent")
	a := must(ns.AddMemory(ctx, MemoryInput{Content: "the staging database is pg-stage-2"}))(t)
	b := must(ns.AddMemory(ctx, MemoryInput{Content: "deploys need a second approval"}))(t)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	hooked := &hookEmbedder{Embedder: embed.NewHash(64), id: "other-model"}
	opts := testOptions(dir)
	opts.Embedder = hooked
	e2 := open(t, opts)
	ns = e2.Namespace("agent")
	var once sync.Once
	hooked.hook = func(call int) {
		if call < 2 { // the first call only probes the vector size
			return
		}
		once.Do(func() {
			// Change a memory without touching its text, while Reembed is
			// waiting for vectors.
			if _, err := ns.UpdateMemory(ctx, MemoryPatch{ID: a.ID, Kind: ptr("incident")}); err != nil {
				t.Errorf("concurrent update: %v", err)
			}
		})
	}
	res := must(ns.Reembed(ctx))(t)
	if res.Reembedded != 2 {
		t.Errorf("reembedded %d memories, want 2", res.Reembedded)
	}
	r := reader(t, ns)
	for _, id := range []string{a.ID, b.ID} {
		if m := must(r.GetMemory(id, true))(t); len(m.Embedding) == 0 {
			t.Errorf("memory %s (%q, kind %q) was left without a vector", id, m.Content, m.Kind)
		}
	}
	if m := must(r.GetMemory(a.ID, false))(t); m.Kind != "incident" {
		t.Errorf("the concurrent update was lost: kind %q", m.Kind)
	}
}

// Re-embedding ends, with nothing left out, even when a memory is changed
// during every pass that lets writers in.
func TestReembedFinishesUnderConstantChange(t *testing.T) {
	dir := t.TempDir()
	e := open(t, testOptions(dir))
	a := must(e.Namespace("agent").AddMemory(ctx, MemoryInput{Content: "the staging database is pg-stage-2"}))(t)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	hooked := &hookEmbedder{Embedder: embed.NewHash(64), id: "other-model"}
	opts := testOptions(dir)
	opts.Embedder = hooked
	ns := open(t, opts).Namespace("agent")
	updates := 0
	hooked.hook = func(call int) {
		// Call 1 probes the vector size; the next ones are the passes that
		// do not hold writers off.
		if call < 2 || call > 1+reembedPatientPasses {
			return
		}
		updates++
		if _, err := ns.UpdateMemory(ctx, MemoryPatch{ID: a.ID, Kind: ptr(fmt.Sprintf("kind-%d", call))}); err != nil {
			t.Errorf("concurrent update: %v", err)
		}
	}
	res := must(ns.Reembed(ctx))(t)
	if updates != reembedPatientPasses {
		t.Fatalf("the memory was changed during %d passes, want %d", updates, reembedPatientPasses)
	}
	if res.Reembedded != 1 {
		t.Errorf("reembedded %d memories, want 1", res.Reembedded)
	}
	if m := must(reader(t, ns).GetMemory(a.ID, true))(t); len(m.Embedding) == 0 {
		t.Fatalf("the memory was left without a vector (kind %q)", m.Kind)
	}
}

// A reader of the present follows the namespace's name: it sees a namespace
// created after the reader was, and never the leftovers of a deleted one.
func TestLiveReaderFollowsTheName(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")
	r := reader(t, ns) // nothing has been written yet
	if st := statsOf(t, r); st.Exists {
		t.Fatalf("a namespace nobody wrote to exists: %+v", st)
	}
	must(ns.PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`1`)}))(t)
	must(r.GetState("", "k"))(t)

	if ok := must(e.DeleteNamespace(ctx, "agent"))(t); !ok {
		t.Fatal("delete reported nothing deleted")
	}
	if _, err := r.GetState("", "k"); CodeOf(err) != CodeNotFound {
		t.Fatalf("a deleted namespace is still readable (err %v)", err)
	}
	second := must(ns.PutState(ctx, StatePut{Key: "k2", Value: json.RawMessage(`2`)}))(t)
	must(r.GetState("", "k2"))(t)

	// A reader fixed at a point stays there through all of that.
	fixed := must(ns.Read(AsOf{Seq: ptr(second.Seq)}))(t)
	must(ns.PutState(ctx, StatePut{Key: "k3", Value: json.RawMessage(`3`)}))(t)
	must(fixed.GetState("", "k2"))(t)
	if _, err := fixed.GetState("", "k3"); CodeOf(err) != CodeNotFound {
		t.Fatalf("a reader fixed before k3 was written sees it (err %v)", err)
	}
	must(r.GetState("", "k3"))(t)

	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := r.GetState("", "k3"); CodeOf(err) != CodeUnavailable {
		t.Fatalf("reading through a closed engine: %v, want unavailable", err)
	}
	must(fixed.GetState("", "k2"))(t) // a past point is what it was
}

// A reader fixed at the latest write is shared by goroutines while the
// namespace moves on; every one of them keeps seeing that write.
func TestPinnedReaderUnderConcurrentWrites(t *testing.T) {
	ns := newEngine(t).Namespace("agent")
	first := must(ns.PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`0`)}))(t)
	r := must(ns.Read(AsOf{Seq: ptr(first.Seq)}))(t)
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				doc, err := r.GetState("", "k")
				if err != nil || string(doc.Value) != "0" {
					t.Errorf("pinned reader sees %v (err %v), want the first value", doc, err)
					return
				}
			}
		}()
	}
	for i := 1; i <= 50; i++ {
		must(ns.PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(strconv.Itoa(i))}))(t)
	}
	wg.Wait()
	if st := statsOf(t, r); st.Seq != first.Seq {
		t.Fatalf("pinned reader moved to seq %d", st.Seq)
	}
}

// A snapshot belongs to one incarnation of a namespace and to one moment.
func TestSnapshotCacheKeys(t *testing.T) {
	opts := testOptions(t.TempDir())
	clock := newClock()
	opts.Now = clock.Now
	e := open(t, opts)
	ns := e.Namespace("agent")
	first := must(ns.PutState(ctx, StatePut{Key: "a", Value: json.RawMessage(`1`)}))(t)
	must(ns.PutState(ctx, StatePut{Key: "b", Value: json.RawMessage(`2`)}))(t)

	// Two moments centuries apart whose nanosecond counts are equal after
	// wrapping around must not share a snapshot.
	at := first.UpdatedAt
	wrapped := at.Add(time.Duration(math.MinInt64)).Add(time.Duration(math.MinInt64))
	if wrapped.UnixNano() != at.UnixNano() || !wrapped.Before(at) {
		t.Skip("this platform does not wrap UnixNano the way the test needs")
	}
	if st := must(must(ns.Read(AsOf{Time: &wrapped}))(t).Stats())(t); st.Seq != 0 {
		t.Fatalf("as of year %d: seq %d, want 0", wrapped.Year(), st.Seq)
	}
	if st := must(must(ns.Read(AsOf{Time: &at}))(t).Stats())(t); st.Seq != first.Seq || st.StateDocs != 1 {
		t.Fatalf("as of the first write: seq %d with %d documents, want seq %d with 1", st.Seq, st.StateDocs, first.Seq)
	}

	// A snapshot that a slow reader files after its namespace was deleted
	// must never be served for a new namespace of the same name.
	old := must(e.open("agent", false))(t)
	stale, _, err := e.snapshot(old, AsOf{Seq: ptr(uint64(1))})
	if err != nil || stale == nil {
		t.Fatalf("snapshot of the first write: %v, %v", stale, err)
	}
	if ok := must(e.DeleteNamespace(ctx, "agent"))(t); !ok {
		t.Fatal("delete reported nothing deleted")
	}
	// Whatever might leave an entry of the old namespace behind, it must not
	// be found under the new one. (put itself refuses a namespace that is
	// gone, which is checked right after.)
	e.views.put(old, "s1", stale, e.views.generation(old))
	if len(e.views.entries) != 0 {
		t.Fatal("a snapshot of a deleted namespace was cached")
	}
	e.views.entries = append(e.views.entries, viewEntry{old, "s1", stale})
	must(ns.PutState(ctx, StatePut{Key: "fresh", Value: json.RawMessage(`1`)}))(t)
	must(ns.PutState(ctx, StatePut{Key: "fresher", Value: json.RawMessage(`2`)}))(t)
	r := must(ns.Read(AsOf{Seq: ptr(uint64(1))}))(t)
	if _, err := r.GetState("", "a"); CodeOf(err) != CodeNotFound {
		t.Fatalf("the recreated namespace serves the deleted one's data (err %v)", err)
	}
	must(r.GetState("", "fresh"))(t)
}

// The first vector fixes a namespace's vector space. A vector from a client
// must not bind the namespace to a space the server's embedder cannot write
// into, or every later write would fail.
func TestClientVectorMustFitTheServersEmbedder(t *testing.T) {
	e := newEngine(t) // hash embedder, 64 dimensions
	ns := e.Namespace("agent")
	_, err := ns.AddMemory(ctx, MemoryInput{Content: "three numbers", Embedding: []float32{1, 0, 0}})
	wantCode(t, err, CodeInvalidArgument)
	if !strings.Contains(err.Error(), "64") {
		t.Fatalf("the error does not say what size is expected: %v", err)
	}
	must(ns.AddMemory(ctx, MemoryInput{Content: "embedded by the server"}))(t)

	// A vector of the right size is taken to be from the same model.
	other := e.Namespace("other")
	vec := make([]float32, 64)
	vec[7] = 1
	must(other.AddMemory(ctx, MemoryInput{Content: "client vector first", Embedding: vec}))(t)
	must(other.AddMemory(ctx, MemoryInput{Content: "then the server's"}))(t)
	if res := search(t, other, MemoryQuery{Query: "server", Mode: ModeVector}); len(res.Memories) != 2 {
		t.Fatalf("vector search found %d memories, want 2", len(res.Memories))
	}

	// Without a server embedder the client's vectors define the space.
	opts := testOptions(t.TempDir())
	opts.Embedder = nil
	bare := open(t, opts).Namespace("agent")
	must(bare.AddMemory(ctx, MemoryInput{Content: "three numbers", Embedding: []float32{1, 0, 0}}))(t)
	_, err = bare.AddMemory(ctx, MemoryInput{Content: "four numbers", Embedding: []float32{1, 0, 0, 0}})
	wantCode(t, err, CodeInvalidArgument)
}

// Names that differ only in a vowel sign or tone mark are different names.
// Folding must ignore case and punctuation, not parts of words.
func TestNameMatchingKeepsCombiningMarks(t *testing.T) {
	ns := newEngine(t).Namespace("agent")
	resolve := func(name string) *EntityResolution {
		t.Helper()
		return must(ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: name}))(t)
	}
	for _, pair := range [][2]string{
		{"रीता", "रितु"},   // Devanagari: same consonants, different vowel signs
		{"สุดา", "สีดา"},   // Thai
		{"قَلْب", "قُلُب"}, // Arabic with different short vowels
	} {
		a, b := resolve(pair[0]), resolve(pair[1])
		if !a.Created || !b.Created || a.Entity.ID == b.Entity.ID {
			t.Errorf("%q and %q resolved to the same entity", pair[0], pair[1])
		}
		if again := resolve(pair[0]); again.Created || again.Entity.ID != a.Entity.ID {
			t.Errorf("%q does not resolve to itself", pair[0])
		}
	}
	acme := resolve("ACME, Inc.")
	if again := resolve("acme inc"); again.Created || again.Entity.ID != acme.Entity.ID {
		t.Error("case and punctuation should still be ignored")
	}
	if got := normalizeName("  Dr.  José-María  O'Neil "); got != "dr josé maría o neil" {
		t.Errorf("normalizeName = %q", got)
	}
}

// Every stored entity obeys the limits, so that no later change to it fails
// for a reason the caller did not cause.
func TestMergeRespectsTheAliasLimit(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.Limits.MaxAliases = 4
	e := open(t, opts)
	ns := e.Namespace("agent")
	a := must(ns.ResolveEntity(ctx, EntityResolve{Type: "org", Name: "Acme", Aliases: []string{"Acme Inc", "Acme Corp"}}))(t).Entity
	b := must(ns.ResolveEntity(ctx, EntityResolve{Type: "org", Name: "ACME Holdings", Aliases: []string{"AH", "Acme Group"}}))(t).Entity

	_, err := ns.MergeEntities(ctx, b.ID, a.ID) // would need 5 aliases
	wantCode(t, err, CodeInvalidArgument)
	if !strings.Contains(err.Error(), "entity_update") {
		t.Fatalf("the error does not say how to proceed: %v", err)
	}
	must(reader(t, ns).GetEntity(EntityRef{ID: b.ID}))(t) // nothing was merged

	must(ns.UpdateEntity(ctx, EntityPatch{ID: b.ID, Aliases: &[]string{"AH"}}))(t)
	must(ns.MergeEntities(ctx, b.ID, a.ID))(t)
	merged := must(ns.UpdateEntity(ctx, EntityPatch{ID: a.ID, Attributes: map[string]any{"sector": "tools"}}))(t)
	if len(merged.Aliases) != 4 {
		t.Fatalf("aliases after merge: %q", merged.Aliases)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	// Lowering the limit later must not make unrelated updates fail.
	opts.Limits.MaxAliases = 2
	ns = open(t, opts).Namespace("agent")
	must(ns.UpdateEntity(ctx, EntityPatch{ID: a.ID, Attributes: map[string]any{"sector": "infra"}}))(t)
	_, err = ns.UpdateEntity(ctx, EntityPatch{ID: a.ID, AddAliases: []string{"One More"}})
	wantCode(t, err, CodeInvalidArgument)
}

// A merge that would not fit the size limit on attributes is refused, with a
// way forward, instead of storing an entity no update could then write.
func TestMergeRespectsTheAttributeLimit(t *testing.T) {
	opts := testOptions(t.TempDir())
	opts.Limits.MaxMetadataBytes = 64
	ns := open(t, opts).Namespace("agent")
	a := must(ns.ResolveEntity(ctx, EntityResolve{Type: "org", Name: "Acme", Attributes: map[string]any{"about": strings.Repeat("a", 40)}}))(t).Entity
	b := must(ns.ResolveEntity(ctx, EntityResolve{Type: "org", Name: "ACME Holdings", Attributes: map[string]any{"notes": strings.Repeat("b", 40)}}))(t).Entity
	_, err := ns.MergeEntities(ctx, b.ID, a.ID)
	wantCode(t, err, CodePayloadTooLarge)
	if !strings.Contains(err.Error(), "entity_update") {
		t.Fatalf("the error does not say how to proceed: %v", err)
	}
	must(ns.UpdateEntity(ctx, EntityPatch{ID: b.ID, Attributes: map[string]any{}}))(t)
	must(ns.MergeEntities(ctx, b.ID, a.ID))(t)
}

// A namespace exists once something has been written to it. A first write
// that is rejected must leave no trace.
func TestRejectedFirstWriteCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	e := open(t, testOptions(dir))

	_, err := e.Namespace("ghost1").PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`1`), IfVersion: ptr(uint64(3))})
	wantCode(t, err, CodeVersionConflict)
	_, err = e.Namespace("ghost2").AddMemory(ctx, MemoryInput{Content: "x", Entities: []EntityRef{{ID: "ent_missing"}}})
	wantCode(t, err, CodeNotFound)
	_, err = e.Namespace("ghost3").AppendEvent(ctx, EventInput{Type: "note", Entities: []EntityRef{{ID: "ent_missing"}}})
	wantCode(t, err, CodeNotFound)

	check := func(e *Engine) {
		t.Helper()
		if list := must(e.Namespaces())(t); len(list) != 0 {
			t.Fatalf("namespaces after rejected writes only: %+v", list)
		}
		for _, name := range []string{"ghost1", "ghost2", "ghost3"} {
			if st := must(reader(t, e.Namespace(name)).Stats())(t); st.Exists {
				t.Fatalf("%s exists: %+v", name, st)
			}
		}
	}
	check(e)
	if existed := must(e.DeleteNamespace(ctx, "ghost1"))(t); existed {
		t.Fatal("deleting a namespace that never held anything reported a deletion")
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	e2 := open(t, testOptions(dir))
	check(e2)

	// A write that succeeds brings the namespace into existence as usual.
	must(e2.Namespace("ghost2").PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`1`)}))(t)
	if list := must(e2.Namespaces())(t); len(list) != 1 || list[0].Name != "ghost2" {
		t.Fatalf("namespaces: %+v", list)
	}
}

// Deleting a namespace must not leave its data behind on disk, even when the
// process stopped between unlinking the namespace and removing its files.
func TestLeftoverTrashIsRemovedAtOpen(t *testing.T) {
	dir := t.TempDir()
	e := open(t, testOptions(dir))
	must(e.Namespace("agent").AddMemory(ctx, MemoryInput{Content: "secret"}))(t)
	if ok := must(e.DeleteNamespace(ctx, "agent"))(t); !ok {
		t.Fatal("delete reported nothing deleted")
	}
	if left, _ := os.ReadDir(filepath.Join(dir, "trash")); len(left) != 0 {
		t.Fatalf("trash after a delete: %v", left)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	// What a crash in the middle of a delete leaves behind.
	doomed := filepath.Join(dir, "trash", "agent.abc123")
	if err := os.MkdirAll(doomed, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(doomed, "00000000000000000000.wal"), []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	open(t, testOptions(dir))
	if left, _ := os.ReadDir(filepath.Join(dir, "trash")); len(left) != 0 {
		t.Fatalf("trash survived a restart: %v", left)
	}
}

// A merge patch applied to something that is not an object starts from an
// empty object, so its nulls delete rather than being stored.
func TestMergeOntoANonObject(t *testing.T) {
	ns := newEngine(t).Namespace("agent")
	must(ns.PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`"just a string"`)}))(t)
	doc := must(ns.PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`{"a":1,"b":null,"c":{"d":null,"e":2}}`), Merge: true}))(t)
	if string(doc.Value) != `{"a":1,"c":{"e":2}}` {
		t.Fatalf("merged value = %s", doc.Value)
	}
}

func TestNamespaceNamesAreSafeOnEveryFilesystem(t *testing.T) {
	for _, name := range []string{"a.", "team..", "x-."} {
		if err := ValidateNamespace(name); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("namespace %q was accepted; a trailing dot is dropped by some filesystems", name)
		}
	}
	for _, name := range []string{"a", "a.b", "team-1_x", "v1.2"} {
		if err := ValidateNamespace(name); err != nil {
			t.Errorf("namespace %q was rejected: %v", name, err)
		}
	}
	for _, name := range []string{"con", "nul", "com1", "lpt9", "aux.txt"} {
		if !windowsReserved(name) {
			t.Errorf("%q should be recognized as a Windows device name", name)
		}
	}
	for _, name := range []string{"console", "com", "com10", "a.con", "null"} {
		if windowsReserved(name) {
			t.Errorf("%q is not a Windows device name", name)
		}
	}
}

// Group commit: concurrent writers under fsync=always share flushes, and
// every write that was acknowledged is there after a restart, whatever kind
// of write it was.
func TestConcurrentAcknowledgedWritesSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.Sync = SyncAlways
	e := open(t, opts)
	ns := e.Namespace("agent")
	const writers, each = 8, 15
	var wg sync.WaitGroup
	var mu sync.Mutex
	acked := map[string]string{} // what each acknowledged write left behind
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				key := fmt.Sprintf("w%d-%d", w, i)
				var got string
				switch i % 3 {
				case 0:
					m, err := ns.AddMemory(ctx, MemoryInput{Content: "note " + key})
					if err != nil {
						t.Error(err)
						return
					}
					got = "memory " + m.ID
				case 1:
					if _, err := ns.PutState(ctx, StatePut{Key: key, Value: json.RawMessage(`1`)}); err != nil {
						t.Error(err)
						return
					}
					got = "state " + key
				default:
					evs, err := ns.AppendEvents(ctx, []EventInput{{Type: "tool.call", Tool: key}})
					if err != nil {
						t.Error(err)
						return
					}
					got = "event " + evs[0].ID
				}
				mu.Lock()
				acked[key] = got
				mu.Unlock()
			}
		}(w)
	}
	wg.Wait()
	live := dump(t, ns)
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e = open(t, opts)
	ns = e.Namespace("agent")
	if replayed := dump(t, ns); replayed != live {
		t.Fatalf("state after restart differs from live state")
	}
	r := must(ns.Read(AsOf{}))(t)
	for key, what := range acked {
		kind, id, _ := strings.Cut(what, " ")
		var err error
		switch kind {
		case "memory":
			_, err = r.GetMemory(id, false)
		case "state":
			_, err = r.GetState("", id)
		case "event":
			_, err = r.GetEvent(id)
		}
		if err != nil {
			t.Fatalf("acknowledged write %s (%s) is missing after restart: %v", key, what, err)
		}
	}
	if n := len(acked); n != writers*each {
		t.Fatalf("%d writes acknowledged, want %d", n, writers*each)
	}
}

// The vector index clusters a large namespace and then reads only part of
// it. Its answers depend on the vectors alone, so a restarted process (which
// reloads them from a snapshot or the log, in another order) answers the same
// way, and on text the hash embedder clusters well they match an exact scan.
func TestVectorIndexAnswersTheSameAfterRestart(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.VectorIndexMinSize = 300
	topics := []string{"billing invoice refund", "deploy cluster rollback", "login session password", "calendar meeting reminder"}
	e := open(t, opts)
	ns := e.Namespace("agent")
	var inputs []MemoryInput
	for i := 0; i < 800; i++ {
		inputs = append(inputs, MemoryInput{Content: fmt.Sprintf("%s note %d", topics[i%len(topics)], i%37)})
		if len(inputs) == 200 {
			must(ns.AddMemories(ctx, inputs))(t)
			inputs = nil
		}
	}
	search := func(e *Engine) string {
		t.Helper()
		r := must(e.Namespace("agent").Read(AsOf{}))(t)
		var out []string
		for _, q := range []string{"refund an invoice", "rollback the deploy", "meeting reminder note 5"} {
			res := must(r.SearchMemories(ctx, MemoryQuery{Query: q, Mode: ModeVector, Limit: 10}))(t)
			for _, h := range res.Memories {
				out = append(out, fmt.Sprintf("%s %.5f", h.ID, *h.VectorScore))
			}
		}
		return strings.Join(out, "\n")
	}
	clusters := func(e *Engine) int {
		t.Helper()
		ns := must(e.open("agent", false))(t)
		ns.mu.RLock()
		defer ns.mu.RUnlock()
		return ns.st.vecs.(*vector.IVF).Clusters()
	}
	live := search(e)
	if n := clusters(e); n < 10 {
		t.Fatalf("the index has %d clusters; the test needs it clustered", n)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	e = open(t, opts)
	if got := search(e); got != live {
		t.Fatalf("answers changed after a restart\n--- live ---\n%s\n--- restarted ---\n%s", live, got)
	}
	if n := clusters(e); n < 10 {
		t.Fatalf("after a restart the index has %d clusters", n)
	}
	e.Close()
	exactOpts := opts
	exactOpts.ExactVectorSearch = true
	e = open(t, exactOpts)
	if got := search(e); got != live {
		t.Fatalf("clustered search differs from an exact scan\n--- clustered ---\n%s\n--- exact ---\n%s", live, got)
	}
}

// A namespace's vectors are as wide as the first one stored. Without a
// server embedder that is the client's choice, so the width is bounded: one
// memory must not be able to carry megabytes of vector, and every later
// search pay for it.
func TestEmbeddingWidthIsBounded(t *testing.T) {
	opts := testOptions(t.TempDir())
	opts.Embedder = nil
	ns := open(t, opts).Namespace("agent")
	wide := make([]float32, MaxEmbeddingDims+1)
	wide[0] = 1
	_, err := ns.AddMemory(ctx, MemoryInput{Content: "too wide", Embedding: wide})
	wantCode(t, err, CodeInvalidArgument)
	must(ns.AddMemory(ctx, MemoryInput{Content: "widest allowed", Embedding: wide[:MaxEmbeddingDims]}))(t)
}

// context_get returns each requested document once, and refuses more keys
// than it will ever return: a small request must not produce a response
// hundreds of times its size by naming one large document again and again.
func TestContextKeysAreBoundedAndDeduplicated(t *testing.T) {
	ns := newEngine(t).Namespace("agent")
	must(ns.PutState(ctx, StatePut{Collection: "c", Key: "k", Value: json.RawMessage(`{"big":true}`)}))(t)
	r := must(ns.Read(AsOf{}))(t)
	got := must(r.Context(ctx, ContextQuery{Collection: "c", Keys: []string{"k", "k", "k", "missing"}}))(t)
	if len(got.State) != 1 {
		t.Fatalf("got %d documents for one key named three times, want 1", len(got.State))
	}
	many := make([]string, MaxContextKeys+1)
	for i := range many {
		many[i] = fmt.Sprintf("k%d", i)
	}
	_, err := r.Context(ctx, ContextQuery{Collection: "c", Keys: many})
	wantCode(t, err, CodeInvalidArgument)
	must(r.Context(ctx, ContextQuery{Collection: "c", Keys: many[:MaxContextKeys]}))(t)
}

// A snapshot is checked against the invariants that applying records keeps:
// a name or a redirect points at an entity that exists, and every version
// in a document's history is there. One that breaks them is refused (and
// the namespace rebuilt from the log) instead of loaded and left to panic
// in a read.
func TestSnapshotWithDanglingReferencesIsRefused(t *testing.T) {
	dir := seedNamespace(t)
	snaps, err := listSnapshots(dir)
	if err != nil || len(snaps) == 0 {
		t.Fatalf("no snapshot: %v", err)
	}
	data := must(os.ReadFile(snaps[len(snaps)-1].path))(t)
	cut := bytes.LastIndexByte(data[:len(data)-1], '\n')
	body := data[len(snapMagic) : cut+1]
	if _, _, err := decodeSnapshot(frameSnapshot(body), defaultStateHistory, vector.Config{}); err != nil {
		t.Fatalf("the unchanged snapshot is refused: %v", err)
	}
	for name, extra := range map[string]string{
		"name to a missing entity":     `{"k":["person\u0000bob","ent_missing"]}`,
		"redirect to a missing entity": `{"r":["ent_gone","ent_missing"]}`,
		"null in a history":            `{"d":{"c":"x","k":"y","h":[null,{"collection":"x","key":"y","version":2,"value":{}}]}}`,
	} {
		crafted := append(append([]byte(nil), body...), extra+"\n"...)
		if _, _, err := decodeSnapshot(frameSnapshot(crafted), defaultStateHistory, vector.Config{}); err == nil {
			t.Errorf("%s: snapshot accepted", name)
		}
	}
}

// A panic while resolving an entity must not leave the namespace locked:
// the server recovers from it, and every later write would wait forever.
func TestResolveEntityReleasesTheLockWhenItPanics(t *testing.T) {
	ns := newEngine(t).Namespace("agent")
	must(ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Ada"}))(t)
	n := must(ns.e.open("agent", false))(t)
	n.mu.Lock()
	n.st.names[nameKey("person", normalizeName("Bob"))] = "ent_missing" // breaks the invariant
	n.mu.Unlock()
	func() {
		defer func() { recover() }()
		ns.ResolveEntity(ctx, EntityResolve{Type: "person", Name: "Bob"})
	}()
	if !n.mu.TryLock() {
		t.Fatal("the namespace is still locked after a panic in ResolveEntity")
	}
	n.mu.Unlock()
}
