package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravistakumar/holdfast/embed"
)

var ctx = context.Background()

// fakeClock is a commit clock that advances by a fixed step on every reading,
// so tests get distinct, predictable timestamps.
type fakeClock struct {
	mu   sync.Mutex
	t    time.Time
	step time.Duration
}

func newClock() *fakeClock {
	return &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), step: time.Second}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(c.step)
	return c.t
}

func (c *fakeClock) Peek() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// renamed is an embedder that produces the same vectors as another but claims
// a different vector space, to exercise embedder changes.
type renamed struct {
	embed.Embedder
	id string
}

func (r renamed) ID() string { return r.id }

func testOptions(dir string) Options {
	return Options{Dir: dir, Embedder: embed.NewHash(64), Sync: SyncNever, Now: newClock().Now}
}

func open(t *testing.T, opts Options) *Engine {
	t.Helper()
	e, err := Open(opts)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { e.Close() })
	return e
}

func newEngine(t *testing.T) *Engine {
	t.Helper()
	return open(t, testOptions(t.TempDir()))
}

func must[T any](v T, err error) func(t *testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return v
	}
}

func wantCode(t *testing.T, err error, code Code) {
	t.Helper()
	if CodeOf(err) != code {
		t.Fatalf("error = %v, want code %s", err, code)
	}
}

func reader(t *testing.T, n *Namespace) *Reader {
	t.Helper()
	return must(n.Read(AsOf{}))(t)
}

func search(t *testing.T, n *Namespace, q MemoryQuery) *MemorySearchResult {
	t.Helper()
	return must(reader(t, n).SearchMemories(ctx, q))(t)
}

func contents(hits []MemoryHit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.Content
	}
	return out
}

func ptr[T any](v T) *T { return &v }

func statsOf(t *testing.T, r *Reader) NamespaceStats {
	t.Helper()
	return must(r.Stats())(t)
}

func TestMemoryLifecycle(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")

	deploy := must(ns.AddMemory(ctx, MemoryInput{
		Content: "The deploy script failed on the staging cluster because of an expired token",
		Kind:    "episode", Metadata: map[string]any{"project": "atlas", "priority": 2},
	}))(t)
	must(ns.AddMemory(ctx, MemoryInput{
		Content: "Ada prefers short answers with code examples", Kind: "preference",
		Metadata: map[string]any{"project": "atlas", "priority": 1},
	}))(t)
	must(ns.AddMemory(ctx, MemoryInput{Content: "Grandma's bread recipe uses two cups of flour", Kind: "fact"}))(t)

	if !strings.HasPrefix(deploy.ID, "mem_") || deploy.Seq == 0 || deploy.CreatedAt.IsZero() {
		t.Fatalf("stored memory is incomplete: %+v", deploy)
	}

	// Hybrid search finds the right memory first and explains its ranking.
	res := search(t, ns, MemoryQuery{Query: "why did deploying to staging fail?"})
	if res.Mode != ModeHybrid || len(res.Memories) == 0 || res.Memories[0].ID != deploy.ID {
		t.Fatalf("hybrid search: mode %q, results %q", res.Mode, contents(res.Memories))
	}
	top := res.Memories[0]
	if top.Score <= 0 || top.Score > 1 || top.VectorScore == nil || top.TextScore == nil {
		t.Fatalf("top hit scores: %+v", top)
	}
	if top.Embedding != nil {
		t.Fatal("embedding returned without being asked for")
	}

	// Each mode works on its own.
	for _, mode := range []string{ModeVector, ModeText} {
		res := search(t, ns, MemoryQuery{Query: "bread flour recipe", Mode: mode, Limit: 1})
		if res.Mode != mode || len(res.Memories) != 1 || !strings.Contains(res.Memories[0].Content, "bread") {
			t.Fatalf("%s search: mode %q, results %q", mode, res.Mode, contents(res.Memories))
		}
	}

	// No query means most recent first.
	res = search(t, ns, MemoryQuery{})
	if res.Mode != ModeRecent || len(res.Memories) != 3 || !strings.Contains(res.Memories[0].Content, "bread") {
		t.Fatalf("recent: mode %q, results %q", res.Mode, contents(res.Memories))
	}

	// Filters narrow before ranking.
	res = search(t, ns, MemoryQuery{Query: "answers", Filter: map[string]any{"priority": map[string]any{"$gte": 2}}})
	if len(res.Memories) != 1 || res.Memories[0].ID != deploy.ID {
		t.Fatalf("metadata filter: %q", contents(res.Memories))
	}
	res = search(t, ns, MemoryQuery{Kind: "preference"})
	if len(res.Memories) != 1 || res.Memories[0].Kind != "preference" {
		t.Fatalf("kind filter: %q", contents(res.Memories))
	}
	if res := search(t, ns, MemoryQuery{Query: "deploy", MinSimilarity: ptr(0.99)}); len(res.Memories) != 0 {
		t.Fatalf("min_similarity 0.99 kept %q", contents(res.Memories))
	}
	_, err := reader(t, ns).SearchMemories(ctx, MemoryQuery{Filter: map[string]any{"$bogus": 1}})
	wantCode(t, err, CodeInvalidArgument)

	// Update: new content is re-embedded, metadata can be merged.
	upd := must(ns.UpdateMemory(ctx, MemoryPatch{
		ID: deploy.ID, Content: ptr("The rollout to production succeeded after rotating the token"),
		Metadata: map[string]any{"priority": 3, "project": nil}, MergeMetadata: true,
	}))(t)
	if upd.Seq <= deploy.Seq || !upd.UpdatedAt.After(deploy.UpdatedAt) || !upd.CreatedAt.Equal(deploy.CreatedAt) {
		t.Fatalf("update bookkeeping: %+v", upd)
	}
	if _, has := upd.Metadata["project"]; has || upd.Metadata["priority"] != float64(3) {
		t.Fatalf("merged metadata = %v", upd.Metadata)
	}
	if res := search(t, ns, MemoryQuery{Query: "staging cluster", Mode: ModeText}); len(res.Memories) != 0 {
		t.Fatalf("old content still matches: %q", contents(res.Memories))
	}
	if res := search(t, ns, MemoryQuery{Query: "production rollout"}); len(res.Memories) == 0 || res.Memories[0].ID != deploy.ID {
		t.Fatalf("new content not found: %q", contents(res.Memories))
	}
	got := must(reader(t, ns).GetMemory(deploy.ID, true))(t)
	if len(got.Embedding) != 64 {
		t.Fatalf("embedding has %d dimensions", len(got.Embedding))
	}

	// Delete is idempotent.
	if ok := must(ns.DeleteMemory(ctx, deploy.ID))(t); !ok {
		t.Fatal("delete reported nothing deleted")
	}
	if ok := must(ns.DeleteMemory(ctx, deploy.ID))(t); ok {
		t.Fatal("second delete reported a deletion")
	}
	_, err = reader(t, ns).GetMemory(deploy.ID, false)
	wantCode(t, err, CodeNotFound)
	_, err = ns.UpdateMemory(ctx, MemoryPatch{ID: deploy.ID, Kind: ptr("x")})
	wantCode(t, err, CodeNotFound)
	if res := search(t, ns, MemoryQuery{Query: "production rollout token"}); len(res.Memories) != 0 && res.Memories[0].ID == deploy.ID {
		t.Fatal("deleted memory still searchable")
	}
}

func TestMemoryValidation(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")
	for name, in := range map[string]MemoryInput{
		"empty content":   {Content: "   "},
		"bad utf8":        {Content: "\xff\xfe"},
		"bad id":          {Content: "x", ID: "has space"},
		"bad entity ref":  {Content: "x", Entities: []EntityRef{{Type: "person"}}},
		"bad entity type": {Content: "x", Entities: []EntityRef{{Type: "a b", Name: "n"}}},
	} {
		if _, err := ns.AddMemory(ctx, in); CodeOf(err) != CodeInvalidArgument {
			t.Errorf("%s: error = %v, want invalid_argument", name, err)
		}
	}
	_, err := ns.AddMemory(ctx, MemoryInput{Content: strings.Repeat("x", 70<<10)})
	wantCode(t, err, CodePayloadTooLarge)
	_, err = ns.AddMemory(ctx, MemoryInput{Content: "x", Entities: []EntityRef{{ID: "ent_missing"}}})
	wantCode(t, err, CodeNotFound)

	// Nothing above may have created the namespace or left partial writes.
	if st := statsOf(t, reader(t, ns)); st.Seq != 0 || st.Memories != 0 || st.Entities != 0 {
		t.Fatalf("failed writes left state behind: %+v", st)
	}

	// A caller-chosen ID makes a retry detectable.
	must(ns.AddMemory(ctx, MemoryInput{ID: "m-1", Content: "first"}))(t)
	_, err = ns.AddMemory(ctx, MemoryInput{ID: "m-1", Content: "again"})
	wantCode(t, err, CodeAlreadyExists)

	// A batch is all or nothing, and says which item was wrong.
	_, err = ns.AddMemories(ctx, []MemoryInput{{Content: "ok"}, {Content: ""}})
	wantCode(t, err, CodeInvalidArgument)
	if AsError(err).Details["index"] != 1 {
		t.Fatalf("batch error details = %v", AsError(err).Details)
	}
	if n := statsOf(t, reader(t, ns)).Memories; n != 1 {
		t.Fatalf("%d memories after a failed batch, want 1", n)
	}
	batch := must(ns.AddMemories(ctx, []MemoryInput{{Content: "one"}, {Content: "two"}, {Content: "three"}}))(t)
	if len(batch) != 3 || batch[0].Seq+1 != batch[1].Seq || batch[1].ID >= batch[2].ID {
		t.Fatalf("batch result out of order: %+v", batch)
	}

	_, err = e.Namespace("Not Valid").AddMemory(ctx, MemoryInput{Content: "x"})
	wantCode(t, err, CodeInvalidArgument)
}

func TestStateDocuments(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")
	put := func(in StatePut) *StateDoc { t.Helper(); return must(ns.PutState(ctx, in))(t) }

	v1 := put(StatePut{Collection: "tasks", Key: "t1", Value: json.RawMessage(`{"title": "ship", "status": "open", "n": 12345678901234567890}`)})
	if v1.Version != 1 || string(v1.Value) != `{"title":"ship","status":"open","n":12345678901234567890}` {
		t.Fatalf("first version: %+v", v1)
	}

	// Compare-and-swap.
	_, err := ns.PutState(ctx, StatePut{Collection: "tasks", Key: "t1", Value: json.RawMessage(`1`), IfVersion: ptr(uint64(7))})
	wantCode(t, err, CodeVersionConflict)
	if AsError(err).Details["current_version"] != uint64(1) {
		t.Fatalf("conflict details = %v", AsError(err).Details)
	}
	_, err = ns.PutState(ctx, StatePut{Collection: "tasks", Key: "t1", Value: json.RawMessage(`1`), IfVersion: ptr(uint64(0))})
	wantCode(t, err, CodeVersionConflict) // 0 means "must not exist"
	_, err = ns.PutState(ctx, StatePut{Collection: "tasks", Key: "nope", Value: json.RawMessage(`1`), IfVersion: ptr(uint64(3))})
	wantCode(t, err, CodeVersionConflict)

	// Merge keeps untouched keys, removes nulled ones, and does not round big numbers.
	v2 := put(StatePut{Collection: "tasks", Key: "t1", Value: json.RawMessage(`{"status":"done","title":null}`), Merge: true, IfVersion: ptr(uint64(1))})
	if v2.Version != 2 || string(v2.Value) != `{"n":12345678901234567890,"status":"done"}` || !v2.CreatedAt.Equal(v1.CreatedAt) {
		t.Fatalf("merged version: %+v", v2)
	}

	r := reader(t, ns)
	got := must(r.GetState("tasks", "t1"))(t)
	if got.Version != 2 {
		t.Fatalf("get: %+v", got)
	}
	_, err = r.GetState("tasks", "missing")
	wantCode(t, err, CodeNotFound)
	_, err = ns.PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`{not json`)})
	wantCode(t, err, CodeInvalidArgument)
	_, err = ns.PutState(ctx, StatePut{Key: "k"})
	wantCode(t, err, CodeInvalidArgument)

	// Delete leaves a tombstone: versions keep counting, so a stale writer cannot win.
	_, err = ns.DeleteState(ctx, "tasks", "t1", ptr(uint64(1)))
	wantCode(t, err, CodeVersionConflict)
	if ok := must(ns.DeleteState(ctx, "tasks", "t1", ptr(uint64(2))))(t); !ok {
		t.Fatal("delete reported nothing deleted")
	}
	if ok := must(ns.DeleteState(ctx, "tasks", "t1", nil))(t); ok {
		t.Fatal("second delete reported a deletion")
	}
	_, err = reader(t, ns).GetState("tasks", "t1")
	wantCode(t, err, CodeNotFound)
	v4 := put(StatePut{Collection: "tasks", Key: "t1", Value: json.RawMessage(`"back"`), IfVersion: ptr(uint64(0))})
	if v4.Version != 4 || v4.CreatedAt.Equal(v1.CreatedAt) {
		t.Fatalf("recreated document: %+v", v4)
	}
	// The delete erased the versions before it: history starts at the tombstone.
	hist := must(reader(t, ns).StateHistory("tasks", "t1", 0))(t)
	if len(hist) != 2 || hist[0].Version != 4 || !hist[1].Deleted || hist[1].Version != 3 {
		t.Fatalf("history: %+v", hist)
	}

	// Listing: key order, prefix, filter, pagination.
	for i := 0; i < 5; i++ {
		put(StatePut{Collection: "tasks", Key: fmt.Sprintf("job/%d", i), Value: json.RawMessage(fmt.Sprintf(`{"n":%d}`, i))})
	}
	r = reader(t, ns)
	page := must(r.ListState(StateQuery{Collection: "tasks", Prefix: "job/", Limit: 2}))(t)
	if len(page.Documents) != 2 || page.Documents[0].Key != "job/0" || page.NextCursor == "" {
		t.Fatalf("first page: %+v", page)
	}
	var keys []string
	for cursor := ""; ; {
		p := must(r.ListState(StateQuery{Collection: "tasks", Limit: 2, Cursor: cursor}))(t)
		for _, d := range p.Documents {
			keys = append(keys, d.Key)
		}
		if cursor = p.NextCursor; cursor == "" {
			break
		}
	}
	if strings.Join(keys, ",") != "job/0,job/1,job/2,job/3,job/4,t1" {
		t.Fatalf("paged keys = %v", keys)
	}
	page = must(r.ListState(StateQuery{Collection: "tasks", Filter: map[string]any{"n": map[string]any{"$gt": 2}}}))(t)
	if len(page.Documents) != 2 || page.Documents[0].Key != "job/3" {
		t.Fatalf("filtered list: %+v", page)
	}
	_, err = r.ListState(StateQuery{Cursor: "garbage"})
	wantCode(t, err, CodeInvalidArgument)

	st := statsOf(t, r)
	if st.StateDocs != 6 || st.Collections["tasks"] != 6 {
		t.Fatalf("stats: %+v", st)
	}
}

// Text and JSON come back exactly as they were stored: no escaping added on
// the way into the log or out of it. Agents read these values as text.
func TestValuesAreStoredVerbatim(t *testing.T) {
	dir := t.TempDir()
	e := open(t, testOptions(dir))
	ns := e.Namespace("agent")
	const content = `if a < b && b > c { return "<ok>" }`
	const value = `{"html":"<b>fish & chips</b>","n":12345678901234567890}`

	mem := must(ns.AddMemory(ctx, MemoryInput{Content: content, Metadata: map[string]any{"tag": "<x>"}}))(t)
	must(ns.PutState(ctx, StatePut{Key: "doc", Value: json.RawMessage(value)}))(t)
	must(ns.AppendEvent(ctx, EventInput{Type: "note", Payload: json.RawMessage(value)}))(t)

	check := func(ns *Namespace, when string) {
		t.Helper()
		r := reader(t, ns)
		if got := must(r.GetMemory(mem.ID, false))(t); got.Content != content {
			t.Errorf("%s: memory content %q", when, got.Content)
		}
		if got := must(r.GetState("", "doc"))(t); string(got.Value) != value {
			t.Errorf("%s: state value %s", when, got.Value)
		}
		if got := must(r.ListEvents(EventQuery{}))(t); string(got.Events[0].Payload) != value {
			t.Errorf("%s: event payload %s", when, got.Events[0].Payload)
		}
		log := must(ns.ReadLog(0, 100))(t)
		for _, rec := range log.Records {
			if bytes.Contains(rec.Data, []byte(`\u003c`)) || bytes.Contains(rec.Data, []byte(`\u0026`)) {
				t.Errorf("%s: log record %d escapes its text: %s", when, rec.Seq, rec.Data)
			}
		}
	}
	check(ns, "live")
	e.Close()
	check(open(t, testOptions(dir)).Namespace("agent"), "after restart")
}

func TestStateHistoryIsBounded(t *testing.T) {
	opts := testOptions(t.TempDir())
	opts.StateHistory = 3
	e := open(t, opts)
	ns := e.Namespace("agent")
	for i := 1; i <= 10; i++ {
		must(ns.PutState(ctx, StatePut{Key: "counter", Value: json.RawMessage(fmt.Sprint(i))}))(t)
	}
	hist := must(reader(t, ns).StateHistory("", "counter", 0))(t)
	if len(hist) != 3 || hist[0].Version != 10 || hist[2].Version != 8 {
		t.Fatalf("history: %+v", hist)
	}
}

func TestEvents(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")
	base := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	at := func(min int) *time.Time { return ptr(base.Add(time.Duration(min) * time.Minute)) }

	// Appended out of order on purpose: the timeline sorts by when things happened.
	e3 := must(ns.AppendEvent(ctx, EventInput{Type: "tool_call", Session: "s1", Tool: "search", Status: "ok",
		DurationMS: ptr(int64(120)), Payload: json.RawMessage(`{ "input": {"q": "x"} }`), TS: at(3)}))(t)
	must(ns.AppendEvent(ctx, EventInput{Type: "message", Actor: "user", Session: "s1", TS: at(1)}))(t)
	must(ns.AppendEvent(ctx, EventInput{Type: "message", Actor: "assistant", Session: "s1", TS: at(2)}))(t)
	must(ns.AppendEvent(ctx, EventInput{Type: "message", Actor: "user", Session: "s2", TS: at(4)}))(t)
	must(ns.AppendEvent(ctx, EventInput{Type: "observation", Session: "s1", ParentID: e3.ID, TS: at(3)}))(t)

	if string(e3.Payload) != `{"input":{"q":"x"}}` || !strings.HasPrefix(e3.ID, "evt_") {
		t.Fatalf("stored event: %+v", e3)
	}
	r := reader(t, ns)
	order := func(q EventQuery) string {
		t.Helper()
		var parts []string
		for _, ev := range must(r.ListEvents(q))(t).Events {
			parts = append(parts, fmt.Sprintf("%d:%s", ev.TS.Sub(base)/time.Minute, ev.Type))
		}
		return strings.Join(parts, " ")
	}
	if got := order(EventQuery{}); got != "4:message 3:observation 3:tool_call 2:message 1:message" {
		t.Fatalf("newest first: %s", got)
	}
	if got := order(EventQuery{Order: "asc", Session: "s1"}); got != "1:message 2:message 3:tool_call 3:observation" {
		t.Fatalf("session oldest first: %s", got)
	}
	if got := order(EventQuery{Types: []string{"tool_call", "observation"}, Order: "asc"}); got != "3:tool_call 3:observation" {
		t.Fatalf("type filter: %s", got)
	}
	if got := order(EventQuery{Since: at(2), Until: at(4), Order: "asc"}); got != "2:message 3:tool_call 3:observation" {
		t.Fatalf("time range: %s", got)
	}
	if got := order(EventQuery{ParentID: e3.ID}); got != "3:observation" {
		t.Fatalf("parent filter: %s", got)
	}
	if got := order(EventQuery{Actor: "user", Tool: "search"}); got != "" {
		t.Fatalf("conjunction of filters: %s", got)
	}

	// Pagination visits everything exactly once, in both directions.
	for _, dir := range []string{"asc", "desc"} {
		var seen []string
		for cursor, pages := "", 0; ; pages++ {
			p := must(r.ListEvents(EventQuery{Order: dir, Limit: 2, Cursor: cursor}))(t)
			for _, ev := range p.Events {
				seen = append(seen, ev.ID)
			}
			if cursor = p.NextCursor; cursor == "" {
				if pages != 2 {
					t.Fatalf("%s: %d pages, want 3", dir, pages+1)
				}
				break
			}
		}
		all := must(r.ListEvents(EventQuery{Order: dir}))(t).Events
		if len(seen) != 5 {
			t.Fatalf("%s: paged through %d events", dir, len(seen))
		}
		for i, ev := range all {
			if seen[i] != ev.ID {
				t.Fatalf("%s: page order differs at %d", dir, i)
			}
		}
	}

	got := must(r.GetEvent(e3.ID))(t)
	if got.Tool != "search" || *got.DurationMS != 120 {
		t.Fatalf("get: %+v", got)
	}
	_, err := ns.AppendEvent(ctx, EventInput{Type: "x", ID: e3.ID})
	wantCode(t, err, CodeAlreadyExists)
	_, err = ns.AppendEvent(ctx, EventInput{})
	wantCode(t, err, CodeInvalidArgument)
	_, err = ns.AppendEvent(ctx, EventInput{Type: "x", Payload: json.RawMessage(`{bad`)})
	wantCode(t, err, CodeInvalidArgument)
	_, err = r.ListEvents(EventQuery{Order: "sideways"})
	wantCode(t, err, CodeInvalidArgument)
}

func TestEntities(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")
	resolve := func(in EntityResolve) *EntityResolution { t.Helper(); return must(ns.ResolveEntity(ctx, in))(t) }

	// Looking up must not create anything, not even the namespace.
	if res := resolve(EntityResolve{Type: "org", Name: "Acme", Create: ptr(false)}); res.Entity != nil || res.Created {
		t.Fatalf("lookup created something: %+v", res)
	}
	if list := must(e.Namespaces())(t); len(list) != 0 {
		t.Fatalf("lookup created namespace: %v", list)
	}

	acme := resolve(EntityResolve{Type: "Org", Name: "Acme, Inc.", Aliases: []string{"ACME", "acme inc"}, Attributes: map[string]any{"hq": "Berlin"}})
	if !acme.Created || acme.Entity.Type != "org" || len(acme.Entity.Aliases) != 1 || !strings.HasPrefix(acme.Entity.ID, "ent_") {
		t.Fatalf("created entity: %+v", acme.Entity)
	}
	// The same thing under other spellings resolves, deterministically.
	for name, by := range map[string]string{"acme inc": "name", "ACME,  INC": "name", "acme": "alias"} {
		res := resolve(EntityResolve{Type: "org", Name: name})
		if res.Created || res.Entity.ID != acme.Entity.ID || res.MatchedBy != by {
			t.Fatalf("resolve %q: %+v", name, res)
		}
	}
	// The same name under another type is a different entity.
	if res := resolve(EntityResolve{Type: "project", Name: "Acme"}); !res.Created || res.Entity.ID == acme.Entity.ID {
		t.Fatalf("type is not part of identity: %+v", res)
	}

	// A near miss is a new entity, but the likely duplicate is pointed out.
	corp := resolve(EntityResolve{Type: "org", Name: "Acme Incorporated"})
	if !corp.Created || len(corp.Candidates) == 0 || corp.Candidates[0].Entity.ID != acme.Entity.ID {
		t.Fatalf("near miss: %+v", corp)
	}
	// ...unless the caller opts in to fuzzy matching.
	if res := resolve(EntityResolve{Type: "org", Name: "Acme Incorporatd", MinSimilarity: ptr(0.8)}); res.Created || res.MatchedBy != "similar" || res.Entity.ID != corp.Entity.ID {
		t.Fatalf("fuzzy match: %+v", res)
	}

	// Memories and events link to entities by reference, creating them on the fly.
	m1 := must(ns.AddMemory(ctx, MemoryInput{Content: "Acme renewed their contract", Entities: []EntityRef{{ID: acme.Entity.ID}, {Type: "person", Name: "Ada Lovelace"}, {Type: "Person", Name: "ada lovelace"}}}))(t)
	m2 := must(ns.AddMemory(ctx, MemoryInput{Content: "Acme Incorporated asked for a discount", Entities: []EntityRef{{Type: "org", Name: "Acme Incorporated"}}}))(t)
	must(ns.AppendEvent(ctx, EventInput{Type: "meeting", Entities: []EntityRef{{ID: corp.Entity.ID}}}))(t)
	if len(m1.Entities) != 2 || m1.Entities[0] != acme.Entity.ID || m2.Entities[0] != corp.Entity.ID {
		t.Fatalf("links: %v, %v", m1.Entities, m2.Entities)
	}
	r := reader(t, ns)
	ada := must(r.GetEntity(EntityRef{Type: "person", Name: "ADA LOVELACE"}))(t)
	if ada.ID != m1.Entities[1] || ada.Name != "Ada Lovelace" {
		t.Fatalf("auto-created entity: %+v", ada)
	}
	if res := search(t, ns, MemoryQuery{Entity: &EntityRef{ID: acme.Entity.ID}}); len(res.Memories) != 1 || res.Memories[0].ID != m1.ID {
		t.Fatalf("entity filter: %q", contents(res.Memories))
	}
	if res := search(t, ns, MemoryQuery{Query: "contract", Entity: &EntityRef{Type: "org", Name: "nobody"}}); len(res.Memories) != 0 {
		t.Fatalf("unknown entity filter matched: %q", contents(res.Memories))
	}

	// Update: add an alias, merge attributes; names stay unique within a type.
	upd := must(ns.UpdateEntity(ctx, EntityPatch{ID: acme.Entity.ID, AddAliases: []string{"Acme GmbH"}, Attributes: map[string]any{"size": 40}, MergeAttributes: true}))(t)
	if len(upd.Aliases) != 2 || upd.Attributes["hq"] != "Berlin" || upd.Attributes["size"] != float64(40) {
		t.Fatalf("updated entity: %+v", upd)
	}
	_, err := ns.UpdateEntity(ctx, EntityPatch{ID: acme.Entity.ID, AddAliases: []string{"acme incorporated"}})
	wantCode(t, err, CodeAlreadyExists)
	if AsError(err).Details["entity_id"] != corp.Entity.ID {
		t.Fatalf("conflict details: %v", AsError(err).Details)
	}
	_, err = ns.ResolveEntity(ctx, EntityResolve{Type: "org", Name: "Globex", Aliases: []string{"ACME"}})
	wantCode(t, err, CodeAlreadyExists)

	// Merge: the duplicate folds into the survivor and everything follows it.
	_, err = ns.MergeEntities(ctx, corp.Entity.ID, ada.ID)
	wantCode(t, err, CodeInvalidArgument) // an org is not a person
	_, err = ns.MergeEntities(ctx, corp.Entity.ID, corp.Entity.ID)
	wantCode(t, err, CodeInvalidArgument)
	merged := must(ns.MergeEntities(ctx, corp.Entity.ID, acme.Entity.ID))(t)
	if merged.Memories != 1 || merged.Events != 1 || merged.Merged != corp.Entity.ID ||
		len(merged.Entity.MergedFrom) != 1 || len(merged.Entity.Aliases) != 3 {
		t.Fatalf("merge result: %+v", merged)
	}
	r = reader(t, ns)
	if got := must(r.GetEntity(EntityRef{ID: corp.Entity.ID}))(t); got.ID != acme.Entity.ID {
		t.Fatalf("merged ID resolves to %s", got.ID)
	}
	if got := must(r.GetEntity(EntityRef{Type: "org", Name: "Acme Incorporated"}))(t); got.ID != acme.Entity.ID {
		t.Fatalf("merged name resolves to %s", got.ID)
	}
	if res := search(t, ns, MemoryQuery{Entity: &EntityRef{ID: acme.Entity.ID}}); len(res.Memories) != 2 {
		t.Fatalf("after merge the survivor has %d memories, want 2", len(res.Memories))
	}
	if got := must(r.GetMemory(m2.ID, false))(t); got.Entities[0] != acme.Entity.ID {
		t.Fatalf("memory still points at the merged entity: %v", got.Entities)
	}
	if evs := must(r.ListEvents(EventQuery{Entity: &EntityRef{ID: corp.Entity.ID}}))(t).Events; len(evs) != 1 || evs[0].Entities[0] != acme.Entity.ID {
		t.Fatalf("events after merge: %+v", evs)
	}
	// A reference to the old ID keeps working for new writes.
	m3 := must(ns.AddMemory(ctx, MemoryInput{Content: "late note", Entities: []EntityRef{{ID: corp.Entity.ID}}}))(t)
	if m3.Entities[0] != acme.Entity.ID {
		t.Fatalf("old ID was not redirected on write: %v", m3.Entities)
	}

	// Listing.
	list := must(r.ListEntities(EntityQuery{Type: "org"}))(t)
	if len(list.Entities) != 1 || list.Entities[0].ID != acme.Entity.ID {
		t.Fatalf("list orgs: %+v", list.Entities)
	}
	if list := must(r.ListEntities(EntityQuery{Query: "gmbh"}))(t); len(list.Entities) != 1 {
		t.Fatalf("list by alias text: %+v", list.Entities)
	}
	var names []string
	for cursor := ""; ; {
		p := must(r.ListEntities(EntityQuery{Limit: 1, Cursor: cursor}))(t)
		for _, ent := range p.Entities {
			names = append(names, ent.Type+"/"+ent.Name)
		}
		if cursor = p.NextCursor; cursor == "" {
			break
		}
	}
	if strings.Join(names, " | ") != "org/Acme, Inc. | person/Ada Lovelace | project/Acme" {
		t.Fatalf("paged entities: %v", names)
	}
	_, err = r.GetEntity(EntityRef{ID: "ent_nope"})
	wantCode(t, err, CodeNotFound)
}

// dump renders everything observable about a namespace as JSON, for comparing
// two engines.
func dump(t *testing.T, ns *Namespace) string {
	t.Helper()
	return dumpReader(t, reader(t, ns))
}

// dumpReader is dump for any reader, including one of a past point.
func dumpReader(t *testing.T, r *Reader) string {
	t.Helper()
	out := map[string]any{}
	stats := statsOf(t, r)
	// Where the state came from, how big the log is and how much history is
	// kept differ between engines that hold the same state.
	stats.LogBytes, stats.SnapshotSeq, stats.OldestSeq, stats.OldestTime = 0, 0, 0, nil
	out["stats"] = stats
	out["memories"] = must(r.SearchMemories(ctx, MemoryQuery{Limit: 100, IncludeEmbedding: true}))(t)
	for _, q := range []string{"deploy staging", "token", "acme contract", "zzz"} {
		out["search:"+q] = must(r.SearchMemories(ctx, MemoryQuery{Query: q, Limit: 5}))(t)
	}
	out["events"] = must(r.ListEvents(EventQuery{Order: "asc", Limit: 1000}))(t)
	ents := must(r.ListEntities(EntityQuery{Limit: 1000}))(t)
	out["entities"] = ents
	for coll := range stats.Collections {
		docs := must(r.ListState(StateQuery{Collection: coll, Limit: 1000}))(t)
		out["state:"+coll] = docs
		for _, d := range docs.Documents {
			out["history:"+coll+"/"+d.Key] = must(r.StateHistory(coll, d.Key, 0))(t)
		}
	}
	out["context"] = must(r.Context(ctx, ContextQuery{Query: "deploy"}))(t)
	b, err := json.MarshalIndent(out, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// workload exercises every kind of record, including the awkward ones:
// updates, deletes, tombstones, backfilled events, merges.
func workload(t *testing.T, ns *Namespace) {
	t.Helper()
	a := must(ns.AddMemory(ctx, MemoryInput{Content: "The deploy to staging failed: expired token", Kind: "episode",
		Metadata: map[string]any{"n": 1}, Entities: []EntityRef{{Type: "project", Name: "Atlas"}}}))(t)
	b := must(ns.AddMemory(ctx, MemoryInput{Content: "Acme signed the contract", Entities: []EntityRef{{Type: "org", Name: "Acme"}}}))(t)
	c := must(ns.AddMemory(ctx, MemoryInput{Content: "temporary note"}))(t)
	must(ns.UpdateMemory(ctx, MemoryPatch{ID: a.ID, Content: ptr("The deploy to staging failed twice: expired token"), Kind: ptr("incident")}))(t)
	must(ns.UpdateMemory(ctx, MemoryPatch{ID: b.ID, Metadata: map[string]any{"value": 5000}}))(t)
	must(ns.DeleteMemory(ctx, c.ID))(t)

	for i := 0; i < 4; i++ {
		must(ns.PutState(ctx, StatePut{Collection: "tasks", Key: "t", Value: json.RawMessage(fmt.Sprintf(`{"step":%d}`, i))}))(t)
	}
	must(ns.PutState(ctx, StatePut{Key: "gone", Value: json.RawMessage(`true`)}))(t)
	must(ns.DeleteState(ctx, "", "gone", nil))(t)
	must(ns.PutState(ctx, StatePut{Key: "cfg", Value: json.RawMessage(`{"a":1}`)}))(t)
	must(ns.PutState(ctx, StatePut{Key: "cfg", Value: json.RawMessage(`{"b":2}`), Merge: true}))(t)

	old := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	must(ns.AppendEvent(ctx, EventInput{Type: "message", Session: "s", Payload: json.RawMessage(`{"text":"hi"}`)}))(t)
	must(ns.AppendEvent(ctx, EventInput{Type: "backfill", TS: &old, Entities: []EntityRef{{Type: "org", Name: "ACME"}}}))(t)
	calls := must(ns.AppendEvents(ctx, []EventInput{{Type: "tool_call", Tool: "grep", Payload: json.RawMessage(`{"pattern":"token"}`)}, {Type: "observation"}}))(t)

	dup := must(ns.ResolveEntity(ctx, EntityResolve{Type: "org", Name: "Acme Corp", Attributes: map[string]any{"tier": "gold"}}))(t)
	must(ns.AddMemory(ctx, MemoryInput{Content: "Acme Corp wants a token rotation", Entities: []EntityRef{{ID: dup.Entity.ID}}}))(t)
	acme := must(reader(t, ns).GetEntity(EntityRef{Type: "org", Name: "acme"}))(t)
	must(ns.UpdateEntity(ctx, EntityPatch{ID: acme.ID, AddAliases: []string{"Acme GmbH"}}))(t)
	must(ns.MergeEntities(ctx, dup.Entity.ID, acme.ID))(t)

	// After the merge: a write that names the merged-away entity, and a key
	// written again after its delete (its history starts at the tombstone).
	must(ns.AppendEvent(ctx, EventInput{Type: "note", Entities: []EntityRef{{ID: dup.Entity.ID}}}))(t)
	must(ns.AddMemory(ctx, MemoryInput{Content: "Acme Corp renewed", Entities: []EntityRef{{ID: dup.Entity.ID}}}))(t)
	must(ns.PutState(ctx, StatePut{Key: "gone", Value: json.RawMessage(`"again"`)}))(t)

	// A purge: of a memory deleted long ago, of a live document whose
	// history goes back past a delete, and of a tool call. Then the purged
	// key is written again.
	must(ns.Purge(ctx, PurgeInput{Targets: []PurgeTarget{{MemoryID: c.ID}, {Key: "gone"}, {EventID: calls[0].ID}}, Reason: "workload"}))(t)
	must(ns.PutState(ctx, StatePut{Key: "gone", Value: json.RawMessage(`"after the purge"`)}))(t)
}

// The property everything else rests on: state rebuilt from the log is
// exactly the state the live engine had, whether it is replayed from the
// first record or loaded from a snapshot and the records after it.
func TestReplayReproducesLiveState(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.SnapshotEvery = 10 // periodic snapshots part way through the workload
	e := open(t, opts)
	workload(t, e.Namespace("agent"))
	// Periodic snapshots run in the background and take the state as it is
	// when they get to it, so the last one can land at the very end of the
	// workload. Then write a few more records, so that there is a tail after
	// it to replay; the next periodic snapshot is still far off.
	ns := must(e.open("agent", false))(t)
	ns.bg.Wait()
	ns.wmu.Lock()
	atEnd := ns.st.seq < ns.snapSeq+2
	ns.wmu.Unlock()
	for i := 0; atEnd && i < 3; i++ {
		must(e.Namespace("agent").PutState(ctx, StatePut{Key: fmt.Sprintf("tail-%d", i), Value: json.RawMessage(`1`)}))(t)
	}
	live := dump(t, e.Namespace("agent"))
	liveImage := stateImage(t, e, "agent")
	liveLog := must(e.Namespace("agent").ReadLog(0, 1000))(t)
	if err := e.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	nsDir := filepath.Join(dir, "namespaces", "agent")
	snaps := must(listSnapshots(nsDir))(t)
	if len(snaps) < 2 || snaps[len(snaps)-1].seq != liveLog.LastSeq {
		t.Fatalf("snapshots %+v; want periodic ones and one at the last write (%d)", snaps, liveLog.LastSeq)
	}

	// reopen opens the namespace and checks it against the live one, from
	// the snapshot at want (0: from the first record).
	reopen := func(how string, opts Options, want uint64) *Engine {
		t.Helper()
		e := open(t, opts)
		if replayed := dump(t, e.Namespace("agent")); replayed != live {
			t.Fatalf("%s: state differs from live state\n--- live ---\n%s\n--- replayed ---\n%s", how, live, replayed)
		}
		if image := stateImage(t, e, "agent"); image != liveImage {
			t.Fatalf("%s: internal state differs from live state\n--- live ---\n%s\n--- replayed ---\n%s", how, liveImage, image)
		}
		ns := must(e.open("agent", false))(t)
		ns.wmu.Lock()
		from := ns.snapSeq
		ns.wmu.Unlock()
		if from != want {
			t.Fatalf("%s: loaded from the snapshot at %d, want %d", how, from, want)
		}
		return e
	}

	// From the snapshot written at shutdown: nothing to replay.
	reopen("snapshot", opts, liveLog.LastSeq).Close()

	// From a periodic snapshot and the records after it: the newest one
	// that leaves a few records to replay.
	var tail uint64
	for _, sn := range snaps {
		if sn.seq+2 <= liveLog.LastSeq {
			tail = sn.seq
		} else {
			os.Remove(sn.path)
		}
	}
	if tail == 0 {
		t.Fatalf("no periodic snapshot leaves a tail to replay: %+v", snaps)
	}
	noSnapshots := opts
	noSnapshots.SnapshotEvery = -1
	e = reopen("snapshot and tail", noSnapshots, tail)
	// Time travel starts from the newest snapshot at or before the point.
	var past []string
	for _, seq := range []uint64{3, tail, tail + 1, liveLog.LastSeq - 1} {
		past = append(past, dumpReader(t, must(e.Namespace("agent").Read(AsOf{Seq: ptr(seq)}))(t)))
	}
	e.Close()

	// From the first record, with no snapshot at all.
	for _, s := range must(listSnapshots(nsDir))(t) {
		os.Remove(s.path)
	}
	e2 := reopen("whole log", noSnapshots, 0)
	for i, seq := range []uint64{3, tail, tail + 1, liveLog.LastSeq - 1} {
		if got := dumpReader(t, must(e2.Namespace("agent").Read(AsOf{Seq: ptr(seq)}))(t)); got != past[i] {
			t.Fatalf("as of seq %d, from a snapshot and from the log differ\n--- snapshot ---\n%s\n--- log ---\n%s", seq, past[i], got)
		}
	}
	// And it keeps working: the next write continues the sequence.
	m := must(e2.Namespace("agent").AddMemory(ctx, MemoryInput{Content: "after restart"}))(t)
	if m.Seq != liveLog.LastSeq+1 {
		t.Fatalf("first write after restart has seq %d, want %d", m.Seq, liveLog.LastSeq+1)
	}
}

// stateImage renders a namespace's in-memory state exactly, including what
// no operation shows directly: the snapshot encoding of it, plus the indexes
// a snapshot does not store.
func stateImage(t *testing.T, e *Engine, name string) string {
	t.Helper()
	ns := must(e.open(name, false))(t)
	ns.mu.RLock()
	defer ns.mu.RUnlock()
	st := ns.st
	b := must(encodeSnapshot(st, 0, 0))(t)
	var links []string
	for _, ent := range sortedKeys(st.memsByEnt) {
		links = append(links, ent+"="+strings.Join(sortedKeys(st.memsByEnt[ent]), ","))
	}
	vecs := 0
	if st.vecs != nil {
		vecs = st.vecs.Len()
	}
	return fmt.Sprintf("%s\nlinks %v\nlive docs %d, indexed %d texts, %d vectors", b, links, st.liveDocs, st.text.Len(), vecs)
}

func TestLogIsACompleteOrderedHistory(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")
	workload(t, ns)

	var all []Record
	for after := uint64(0); ; {
		page := must(ns.ReadLog(after, 7))(t)
		all = append(all, page.Records...)
		if page.NextSeq == page.LastSeq {
			break
		}
		after = page.NextSeq
	}
	ops := map[string]int{}
	for i, rec := range all {
		if rec.Seq != uint64(i+1) {
			t.Fatalf("record %d has seq %d", i, rec.Seq)
		}
		if i > 0 && rec.TS.Before(all[i-1].TS) {
			t.Fatalf("commit time went backwards at seq %d", rec.Seq)
		}
		ops[rec.Op]++
	}
	for _, op := range []string{OpNamespaceMeta, OpMemoryPut, OpMemoryDelete, OpStatePut, OpStateDelete, OpEventAppend, OpEntityPut, OpEntityMerge} {
		if ops[op] == 0 {
			t.Errorf("the workload produced no %s record", op)
		}
	}
	if ops[OpNamespaceMeta] != 1 {
		t.Errorf("%d namespace.meta records, want 1", ops[OpNamespaceMeta])
	}
	_, err := ns.ReadLog(uint64(len(all))+5, 10)
	wantCode(t, err, CodeInvalidArgument)
	if page := must(e.Namespace("never").ReadLog(0, 10))(t); len(page.Records) != 0 || page.LastSeq != 0 {
		t.Fatalf("log of an unwritten namespace: %+v", page)
	}
}

func TestActorIsRecorded(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")
	must(ns.AddMemory(WithActor(ctx, "key:ci"), MemoryInput{Content: "x"}))(t)
	page := must(ns.ReadLog(0, 10))(t)
	for _, rec := range page.Records {
		if rec.Actor != "key:ci" {
			t.Fatalf("record %d has actor %q", rec.Seq, rec.Actor)
		}
	}
}

func TestCrashRecovery(t *testing.T) {
	dir := t.TempDir()
	e := open(t, testOptions(dir))
	ns := e.Namespace("agent")
	for i := 0; i < 5; i++ {
		must(ns.PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(fmt.Sprint(i))}))(t)
	}
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}

	// Simulate a crash in the middle of the last write: cut the file short.
	segs, _ := filepath.Glob(filepath.Join(dir, "namespaces", "agent", "*.wal"))
	if len(segs) != 1 {
		t.Fatalf("segments: %v", segs)
	}
	info, _ := os.Stat(segs[0])
	if err := os.Truncate(segs[0], info.Size()-9); err != nil {
		t.Fatal(err)
	}

	e2 := open(t, testOptions(dir))
	ns = e2.Namespace("agent")
	doc := must(reader(t, ns).GetState("", "k"))(t)
	if doc.Version != 4 || string(doc.Value) != "3" {
		t.Fatalf("after a torn write the document is %+v, want version 4", doc)
	}
	// The incomplete write is gone and the log continues cleanly from there.
	next := must(ns.PutState(ctx, StatePut{Key: "k", Value: json.RawMessage(`"new"`), IfVersion: ptr(uint64(4))}))(t)
	if next.Version != 5 || next.Seq != 5 {
		t.Fatalf("write after recovery: %+v", next)
	}
	if torn, _ := filepath.Glob(filepath.Join(dir, "namespaces", "agent", "*.torn-*")); len(torn) != 1 {
		t.Fatalf("the discarded bytes were not kept aside: %v", torn)
	}
}

func TestTimeTravel(t *testing.T) {
	opts := testOptions(t.TempDir())
	clock := newClock()
	opts.Now = clock.Now
	e := open(t, opts)
	ns := e.Namespace("agent")

	must(ns.PutState(ctx, StatePut{Key: "plan", Value: json.RawMessage(`"draft"`)}))(t)
	m := must(ns.AddMemory(ctx, MemoryInput{Content: "the launch date is in March"}))(t)
	then, thenSeq := clock.Peek(), m.Seq
	must(ns.PutState(ctx, StatePut{Key: "plan", Value: json.RawMessage(`"final"`)}))(t)
	must(ns.UpdateMemory(ctx, MemoryPatch{ID: m.ID, Content: ptr("the launch date moved to April")}))(t)
	must(ns.AddMemory(ctx, MemoryInput{Content: "a later memory"}))(t)

	for name, asOf := range map[string]AsOf{"time": {Time: &then}, "seq": {Seq: &thenSeq}} {
		past := must(ns.Read(asOf))(t)
		if doc := must(past.GetState("", "plan"))(t); string(doc.Value) != `"draft"` {
			t.Fatalf("as of %s: plan = %s", name, doc.Value)
		}
		got := must(past.GetMemory(m.ID, false))(t)
		if !strings.Contains(got.Content, "March") {
			t.Fatalf("as of %s: memory = %q", name, got.Content)
		}
		res := must(past.SearchMemories(ctx, MemoryQuery{Query: "launch date"}))(t)
		if len(res.Memories) != 1 || !strings.Contains(res.Memories[0].Content, "March") {
			t.Fatalf("as of %s: search = %q", name, contents(res.Memories))
		}
		if st := statsOf(t, past); st.Seq != thenSeq || st.Memories != 1 {
			t.Fatalf("as of %s: stats = %+v", name, st)
		}
	}
	// The present is unaffected, and asking for "now or later" is just now.
	if doc := must(reader(t, ns).GetState("", "plan"))(t); string(doc.Value) != `"final"` {
		t.Fatalf("present plan = %s", doc.Value)
	}
	future := clock.Peek().Add(time.Hour)
	if st := statsOf(t, must(ns.Read(AsOf{Time: &future}))(t)); st.Memories != 2 {
		t.Fatalf("future read: %+v", st)
	}
	// Before the beginning there is nothing.
	epoch := time.Unix(0, 0)
	if st := statsOf(t, must(ns.Read(AsOf{Time: &epoch}))(t)); st.Exists || st.Seq != 0 {
		t.Fatalf("read before the first write: %+v", st)
	}
	_, err := ns.Read(AsOf{Seq: ptr(uint64(999))})
	wantCode(t, err, CodeInvalidArgument)
	_, err = ns.Read(AsOf{Seq: &thenSeq, Time: &then})
	wantCode(t, err, CodeInvalidArgument)

	// Snapshots are cached and stay correct as the namespace moves on.
	first := must(ns.Read(AsOf{Seq: &thenSeq}))(t)
	must(ns.AddMemory(ctx, MemoryInput{Content: "even later"}))(t)
	again := must(ns.Read(AsOf{Seq: &thenSeq}))(t)
	if first.snap != again.snap {
		t.Fatal("the same snapshot was rebuilt instead of reused")
	}
	if st := statsOf(t, again); st.Memories != 1 {
		t.Fatalf("cached snapshot changed: %+v", st)
	}
}

func TestEmbedderChanges(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	e := open(t, opts)
	ns := e.Namespace("agent")
	a := must(ns.AddMemory(ctx, MemoryInput{Content: "the staging deploy failed"}))(t)
	must(ns.AddMemory(ctx, MemoryInput{Content: "the invoice was paid"}))(t)
	if st := statsOf(t, reader(t, ns)); st.Embedder != "hash-v1:64" || st.Dimensions != 64 {
		t.Fatalf("binding: %+v", st)
	}
	e.Close()

	// Restart with a different embedder. Mixing vector spaces is refused...
	opts.Embedder = renamed{embed.NewHash(32), "other:32"}
	e = open(t, opts)
	ns = e.Namespace("agent")
	_, err := ns.AddMemory(ctx, MemoryInput{Content: "new memory"})
	wantCode(t, err, CodeFailedPrecondition)
	_, err = ns.UpdateMemory(ctx, MemoryPatch{ID: a.ID, Content: ptr("changed")})
	wantCode(t, err, CodeFailedPrecondition)
	// ...reads keep working on keywords, and say why.
	res := search(t, ns, MemoryQuery{Query: "staging deploy"})
	if res.Mode != ModeText || res.Notice == "" || len(res.Memories) != 1 {
		t.Fatalf("search across embedders: %+v", res)
	}
	_, err = reader(t, ns).SearchMemories(ctx, MemoryQuery{Query: "staging", Mode: ModeVector})
	wantCode(t, err, CodeFailedPrecondition)
	// Changes that need no embedding still work.
	must(ns.UpdateMemory(ctx, MemoryPatch{ID: a.ID, Kind: ptr("incident")}))(t)
	e.Close()

	// With no embedder at all, a namespace that has vectors also says why it
	// answers on keywords only.
	none := opts
	none.Embedder = nil
	e = open(t, none)
	ns = e.Namespace("agent")
	if res := search(t, ns, MemoryQuery{Query: "staging deploy"}); res.Mode != ModeText || !strings.Contains(res.Notice, "no embedder") || len(res.Memories) != 1 {
		t.Fatalf("search without an embedder on embedded data: %+v", res)
	}
	e.Close()
	e = open(t, opts)
	ns = e.Namespace("agent")

	// Re-embedding moves the namespace to the new vector space.
	out := must(ns.Reembed(ctx))(t)
	if out.Embedder != "other:32" || out.Dimensions != 32 || out.Reembedded != 2 {
		t.Fatalf("reembed: %+v", out)
	}
	res = search(t, ns, MemoryQuery{Query: "staging deploy"})
	if res.Mode != ModeHybrid || res.Notice != "" || res.Memories[0].ID != a.ID || res.Memories[0].VectorScore == nil {
		t.Fatalf("search after reembed: %+v", res)
	}
	must(ns.AddMemory(ctx, MemoryInput{Content: "new memory"}))(t)
	if out := must(ns.Reembed(ctx))(t); out.Reembedded != 0 {
		t.Fatalf("second reembed touched %d memories", out.Reembedded)
	}
	live := dump(t, ns)
	e.Close()

	// The switch is itself in the log, so it survives a restart.
	e = open(t, opts)
	if replayed := dump(t, e.Namespace("agent")); replayed != live {
		t.Fatalf("state after re-embedding and restart differs\n--- live ---\n%s\n--- replayed ---\n%s", live, replayed)
	}
}

func TestWithoutEmbedder(t *testing.T) {
	opts := testOptions(t.TempDir())
	opts.Embedder = nil
	e := open(t, opts)
	ns := e.Namespace("agent")
	must(ns.AddMemory(ctx, MemoryInput{Content: "keyword search still works"}))(t)
	res := search(t, ns, MemoryQuery{Query: "keyword"})
	if res.Mode != ModeText || len(res.Memories) != 1 || res.Notice != "" {
		t.Fatalf("search without embedder: %+v", res)
	}
	_, err := ns.Reembed(ctx)
	wantCode(t, err, CodeFailedPrecondition)

	// Callers can bring their own vectors.
	own := e.Namespace("byo")
	must(own.AddMemory(ctx, MemoryInput{Content: "north", Embedding: []float32{0, 1, 0}}))(t)
	must(own.AddMemory(ctx, MemoryInput{Content: "east", Embedding: []float32{1, 0, 0}}))(t)
	res = search(t, own, MemoryQuery{Vector: []float32{0.9, 0.1, 0}, Limit: 1})
	if res.Mode != ModeVector || res.Memories[0].Content != "east" {
		t.Fatalf("vector query: %+v", res)
	}
	if st := statsOf(t, reader(t, own)); st.Embedder != "external" || st.Dimensions != 3 {
		t.Fatalf("binding: %+v", st)
	}
	_, err = own.AddMemory(ctx, MemoryInput{Content: "wrong size", Embedding: []float32{1, 0}})
	wantCode(t, err, CodeInvalidArgument)
	_, err = reader(t, own).SearchMemories(ctx, MemoryQuery{Vector: []float32{1, 0}})
	wantCode(t, err, CodeInvalidArgument)
	// A memory without a vector is fine; it is found by keywords.
	must(own.AddMemory(ctx, MemoryInput{Content: "south has no vector"}))(t)
	if res := search(t, own, MemoryQuery{Query: "south"}); len(res.Memories) != 1 {
		t.Fatalf("keyword search in a bring-your-own namespace: %+v", res)
	}
}

func TestContext(t *testing.T) {
	e := newEngine(t)
	ns := e.Namespace("agent")
	workload(t, ns)
	r := reader(t, ns)

	c := must(r.Context(ctx, ContextQuery{Query: "why did the deploy fail", Session: "s", Keys: []string{"cfg", "missing"}}))(t)
	if c.Mode != ModeHybrid || len(c.Memories) == 0 || !strings.Contains(c.Memories[0].Content, "deploy") {
		t.Fatalf("context memories: %+v", c.Memories)
	}
	if len(c.Events) != 1 || c.Events[0].Session != "s" {
		t.Fatalf("context events: %+v", c.Events)
	}
	if len(c.State) != 1 || c.State[0].Key != "cfg" || string(c.State[0].Value) != `{"a":1,"b":2}` {
		t.Fatalf("context state: %+v", c.State)
	}
	if len(c.Entities) == 0 || c.Seq != statsOf(t, r).Seq {
		t.Fatalf("context entities/seq: %+v / %d", c.Entities, c.Seq)
	}

	// With nothing asked for, it is a sensible snapshot of recent activity.
	c = must(r.Context(ctx, ContextQuery{}))(t)
	if c.Mode != ModeRecent || len(c.Memories) != 4 || len(c.Events) != 5 || len(c.State) != 2 { // what workload wrote
		t.Fatalf("default context: %d memories, %d events, %d docs", len(c.Memories), len(c.Events), len(c.State))
	}
	for i := 1; i < len(c.Events); i++ {
		if c.Events[i].TS.Before(c.Events[i-1].TS) {
			t.Fatal("context events are not chronological")
		}
	}
	// Focused on one entity.
	c = must(r.Context(ctx, ContextQuery{Entity: &EntityRef{Type: "org", Name: "Acme"}}))(t)
	if len(c.Memories) != 3 || len(c.Events) != 2 || c.Entities[0].Name != "Acme" {
		t.Fatalf("entity context: %d memories, %d events, entities %+v", len(c.Memories), len(c.Events), c.Entities)
	}
	// An empty namespace yields an empty context, not an error.
	c = must(reader(t, e.Namespace("empty")).Context(ctx, ContextQuery{Query: "anything"}))(t)
	if len(c.Memories)+len(c.Events)+len(c.State) != 0 || c.Seq != 0 {
		t.Fatalf("context of an empty namespace: %+v", c)
	}
}

func TestNamespaces(t *testing.T) {
	dir := t.TempDir()
	e := open(t, testOptions(dir))

	// Reading does not create.
	if st := statsOf(t, reader(t, e.Namespace("ghost"))); st.Exists {
		t.Fatalf("unwritten namespace exists: %+v", st)
	}
	if list := must(e.Namespaces())(t); len(list) != 0 {
		t.Fatalf("namespaces after reads only: %v", list)
	}

	// Namespaces are isolated from one another.
	must(e.Namespace("b").AddMemory(ctx, MemoryInput{Content: "belongs to b"}))(t)
	must(e.Namespace("a").AddMemory(ctx, MemoryInput{Content: "belongs to a"}))(t)
	if res := search(t, e.Namespace("a"), MemoryQuery{Query: "belongs"}); len(res.Memories) != 1 || res.Memories[0].Content != "belongs to a" {
		t.Fatalf("namespace a sees: %q", contents(res.Memories))
	}
	list := must(e.Namespaces())(t)
	if len(list) != 2 || list[0].Name != "a" || list[1].Name != "b" || !list[0].Loaded {
		t.Fatalf("listing: %+v", list)
	}

	// A data directory belongs to one process at a time.
	if _, err := Open(testOptions(dir)); CodeOf(err) != CodeFailedPrecondition {
		t.Fatalf("second Open: %v, want failed_precondition", err)
	}

	// Deleting removes the data, and the name can be reused from scratch.
	old := e.Namespace("a")
	must(old.Read(AsOf{Seq: ptr(uint64(1))}))(t) // leave a snapshot in the cache
	if ok := must(e.DeleteNamespace(ctx, "a"))(t); !ok {
		t.Fatal("delete reported nothing deleted")
	}
	if ok := must(e.DeleteNamespace(ctx, "a"))(t); ok {
		t.Fatal("second delete reported a deletion")
	}
	if _, err := os.Stat(filepath.Join(dir, "namespaces", "a")); !os.IsNotExist(err) {
		t.Fatalf("namespace directory still there: %v", err)
	}
	if st := statsOf(t, reader(t, e.Namespace("a"))); st.Exists {
		t.Fatalf("deleted namespace still has data: %+v", st)
	}
	m := must(e.Namespace("a").AddMemory(ctx, MemoryInput{Content: "fresh start"}))(t)
	if m.Seq != 2 { // namespace.meta, then the memory
		t.Fatalf("recreated namespace starts at seq %d", m.Seq)
	}
	if res := search(t, e.Namespace("a"), MemoryQuery{Query: "belongs", Mode: ModeText}); len(res.Memories) != 0 {
		t.Fatalf("old data visible in the recreated namespace: %q", contents(res.Memories))
	}

	// After Close the directory can be opened again, and the engine refuses work.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	_, err := e.Namespace("b").AddMemory(ctx, MemoryInput{Content: "x"})
	wantCode(t, err, CodeUnavailable)
	e2 := open(t, testOptions(dir))
	if list := must(e2.Namespaces())(t); len(list) != 2 || list[0].Loaded {
		t.Fatalf("listing after reopen: %+v", list)
	}
}

func TestConcurrentUse(t *testing.T) {
	e := newEngine(t)
	const writers, perWriter = 8, 25
	var wg sync.WaitGroup
	errs := make(chan error, 4*writers)

	for w := 0; w < writers; w++ {
		wg.Add(2)
		// Writers: half share one namespace, half get their own.
		go func(w int) {
			defer wg.Done()
			ns := e.Namespace("shared")
			if w%2 == 1 {
				ns = e.Namespace(fmt.Sprintf("own-%d", w))
			}
			for i := 0; i < perWriter; i++ {
				if _, err := ns.AddMemory(ctx, MemoryInput{Content: fmt.Sprintf("writer %d note %d about deploys", w, i),
					Entities: []EntityRef{{Type: "topic", Name: "Deploys"}}}); err != nil {
					errs <- err
					return
				}
				if _, err := ns.AppendEvent(ctx, EventInput{Type: "tick", Session: fmt.Sprint(w)}); err != nil {
					errs <- err
					return
				}
				// A counter incremented with compare-and-swap: lost updates would show.
				for {
					r, err := ns.Read(AsOf{})
					if err != nil {
						errs <- err
						return
					}
					n, version := 0, uint64(0)
					if doc, err := r.GetState("", "counter"); err == nil {
						json.Unmarshal(doc.Value, &n)
						version = doc.Version
					}
					_, err = ns.PutState(ctx, StatePut{Key: "counter", Value: json.RawMessage(fmt.Sprint(n + 1)), IfVersion: &version})
					if err == nil {
						break
					}
					if CodeOf(err) != CodeVersionConflict {
						errs <- err
						return
					}
				}
			}
		}(w)
		// Readers run against the shared namespace the whole time.
		go func() {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				r, err := e.Namespace("shared").Read(AsOf{})
				if err != nil {
					errs <- err
					return
				}
				if _, err := r.SearchMemories(ctx, MemoryQuery{Query: "deploys note"}); err != nil {
					errs <- err
					return
				}
				if _, err := r.Context(ctx, ContextQuery{Query: "deploys"}); err != nil {
					errs <- err
					return
				}
				if _, err := r.Stats(); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent operation failed: %v", err)
	}

	shared := reader(t, e.Namespace("shared"))
	st := statsOf(t, shared)
	wantWrites := (writers / 2) * perWriter
	if st.Memories != wantWrites || st.Events != wantWrites || st.Entities != 1 {
		t.Fatalf("shared namespace: %+v, want %d memories and events and one entity", st, wantWrites)
	}
	doc := must(shared.GetState("", "counter"))(t)
	if string(doc.Value) != fmt.Sprint(wantWrites) || doc.Version != uint64(wantWrites) {
		t.Fatalf("counter = %s at version %d, want %d", doc.Value, doc.Version, wantWrites)
	}
}

// MaxNamespaces refuses the write that would create one namespace too many,
// with an error that says what to do, and nothing else: reads, writes to
// existing namespaces, and namespaces that exist beyond a lowered limit all
// keep working.
func TestMaxNamespaces(t *testing.T) {
	dir := t.TempDir()
	opts := testOptions(dir)
	opts.MaxNamespaces = 2
	e := open(t, opts)
	add := func(e *Engine, ns string) error {
		_, err := e.Namespace(ns).AddMemory(ctx, MemoryInput{Content: "in " + ns})
		return err
	}
	for _, ns := range []string{"a", "b"} {
		if err := add(e, ns); err != nil {
			t.Fatalf("write to %s: %v", ns, err)
		}
	}
	err := add(e, "c")
	if CodeOf(err) != CodeFailedPrecondition || !strings.Contains(err.Error(), "limit of 2 namespaces") || !strings.Contains(err.Error(), "namespace_delete") {
		t.Fatalf("write creating a third namespace: %v, want failed_precondition naming the limit", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "namespaces", "c")); !os.IsNotExist(err) {
		t.Fatalf("a refused namespace left a directory: %v", err)
	}
	if st := statsOf(t, reader(t, e.Namespace("c"))); st.Exists {
		t.Fatalf("reading a refused namespace: %+v", st)
	}
	if err := add(e, "a"); err != nil {
		t.Fatalf("write to an existing namespace at the limit: %v", err)
	}

	// Deleting one makes room.
	must(e.DeleteNamespace(ctx, "b"))(t)
	if err := add(e, "c"); err != nil {
		t.Fatalf("write after a delete made room: %v", err)
	}

	// The count survives a restart, and a lowered limit leaves existing
	// namespaces alone.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	opts.MaxNamespaces = 1
	e = open(t, opts)
	for _, ns := range []string{"a", "c"} {
		if err := add(e, ns); err != nil {
			t.Fatalf("write to existing %s above a lowered limit: %v", ns, err)
		}
	}
	if err := add(e, "d"); CodeOf(err) != CodeFailedPrecondition {
		t.Fatalf("write creating d above a lowered limit: %v, want failed_precondition", err)
	}

	// A directory without records (what a refused first write leaves) is not
	// a namespace: a read neither loads it, which would hold a file open
	// outside the count, nor makes room for it, and a write to it needs room.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "namespaces", "empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	opts.MaxNamespaces = 2
	e = open(t, opts)
	if st := statsOf(t, reader(t, e.Namespace("empty"))); st.Exists {
		t.Fatalf("reading an empty directory: %+v", st)
	}
	e.mu.Lock()
	_, loaded := e.slots["empty"]
	_, counted := e.known["empty"]
	e.mu.Unlock()
	if loaded || counted {
		t.Fatalf("a read of an empty directory loaded it (%v) or counted it (%v)", loaded, counted)
	}
	if err := add(e, "empty"); CodeOf(err) != CodeFailedPrecondition {
		t.Fatalf("write to an empty directory at the limit: %v, want failed_precondition", err)
	}

	// Zero means no limit.
	if err := e.Close(); err != nil {
		t.Fatal(err)
	}
	opts.MaxNamespaces = 0
	e = open(t, opts)
	if err := add(e, "d"); err != nil {
		t.Fatalf("write without a limit: %v", err)
	}
}
