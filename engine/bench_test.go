package engine

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ravistakumar/holdfast/embed"
)

// These benchmarks back the numbers quoted in the README and ARCHITECTURE.md.
// Run them with:
//
//	go test -run '^$' -bench . -benchtime 2000x ./engine/
//
// They use the built-in hash embedder, so they measure Holdfast and not a
// model server.

var benchWords = strings.Fields(`deploy staging cluster token expired rotate secret database migration index
	customer invoice refund billing retry timeout latency cache queue worker schedule report summary
	meeting decision prefers typescript golang python review merge branch release rollback incident
	alert dashboard metric trace error warning config feature flag experiment user account login
	session payment order shipment address email phone calendar reminder task project milestone`)

// benchText returns a deterministic pseudo-sentence of n words.
func benchText(r *rand.Rand, n int) string {
	words := make([]string, n)
	for i := range words {
		words[i] = benchWords[r.Intn(len(benchWords))]
	}
	return strings.Join(words, " ")
}

// benchOptions are the production defaults: the 256-dimension hash embedder
// and the real clock.
func benchOptions(dir string, sync SyncPolicy) Options {
	return Options{Dir: dir, Sync: sync, Embedder: embed.NewHash(0)}
}

func benchEngine(b *testing.B, sync SyncPolicy) *Engine {
	b.Helper()
	e, err := Open(benchOptions(b.TempDir(), sync))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { e.Close() })
	return e
}

// fill adds n memories to ns.
func fill(b *testing.B, ns *Namespace, n int) {
	b.Helper()
	r := rand.New(rand.NewSource(1))
	for i := 0; i < n; i++ {
		if _, err := ns.AddMemory(ctx, MemoryInput{
			Content:  benchText(r, 20),
			Kind:     "fact",
			Metadata: map[string]any{"project": fmt.Sprintf("p%d", i%10)},
		}); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkAddMemory(b *testing.B) {
	for _, sync := range []SyncPolicy{SyncNever, SyncAlways} {
		b.Run("fsync="+sync.String(), func(b *testing.B) {
			ns := benchEngine(b, sync).Namespace("bench")
			r := rand.New(rand.NewSource(1))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := ns.AddMemory(ctx, MemoryInput{Content: benchText(r, 20)}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkAddMemoryConcurrent is many agents writing to one namespace at
// once, each waiting for its own acknowledgement. With fsync=always this is
// the case group commit is for: ns/op is the cost per acknowledged write.
func BenchmarkAddMemoryConcurrent(b *testing.B) {
	for _, writers := range []int{1, 8, 32} {
		b.Run(fmt.Sprintf("fsync=always/writers=%d", writers), func(b *testing.B) {
			ns := benchEngine(b, SyncAlways).Namespace("bench")
			var next atomic.Int64
			var wg sync.WaitGroup
			b.ResetTimer()
			for w := 0; w < writers; w++ {
				wg.Add(1)
				go func(seed int64) {
					defer wg.Done()
					r := rand.New(rand.NewSource(seed))
					for next.Add(1) <= int64(b.N) {
						if _, err := ns.AddMemory(ctx, MemoryInput{Content: benchText(r, 20)}); err != nil {
							b.Error(err)
							return
						}
					}
				}(int64(w))
			}
			wg.Wait()
		})
	}
}

func BenchmarkSearchMemories(b *testing.B) {
	for _, size := range []int{1_000, 10_000, 50_000} {
		e := benchEngine(b, SyncNever)
		ns := e.Namespace("bench")
		fill(b, ns, size)
		reader, err := ns.Read(AsOf{})
		if err != nil {
			b.Fatal(err)
		}
		// The first vector search of a large namespace learns its clustering
		// (see internal/vector.IVF); do it before timing.
		if _, err := reader.SearchMemories(ctx, MemoryQuery{Query: "warm up", Mode: ModeVector}); err != nil {
			b.Fatal(err)
		}
		for _, mode := range []string{ModeHybrid, ModeVector, ModeText} {
			b.Run(fmt.Sprintf("memories=%d/mode=%s", size, mode), func(b *testing.B) {
				r := rand.New(rand.NewSource(2))
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := reader.SearchMemories(ctx, MemoryQuery{Query: benchText(r, 6), Mode: mode, Limit: 10}); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
		b.Run(fmt.Sprintf("memories=%d/filtered", size), func(b *testing.B) {
			r := rand.New(rand.NewSource(2))
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				q := MemoryQuery{Query: benchText(r, 6), Limit: 10, Filter: map[string]any{"project": "p3"}}
				if _, err := reader.SearchMemories(ctx, q); err != nil {
					b.Fatal(err)
				}
			}
		})
		e.Close()
	}
}

func BenchmarkStatePutAndGet(b *testing.B) {
	ns := benchEngine(b, SyncNever).Namespace("bench")
	value := json.RawMessage(`{"status":"running","step":3,"todo":["fetch","parse","summarize"],"owner":"agent-7"}`)
	b.Run("put", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			if _, err := ns.PutState(ctx, StatePut{Collection: "tasks", Key: fmt.Sprintf("task-%d", i%1000), Value: value}); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("get", func(b *testing.B) {
		reader, err := ns.Read(AsOf{})
		if err != nil {
			b.Fatal(err)
		}
		for i := 0; i < b.N; i++ {
			if _, err := reader.GetState("tasks", fmt.Sprintf("task-%d", i%1000)); err != nil && CodeOf(err) != CodeNotFound {
				b.Fatal(err)
			}
		}
	})
}

func BenchmarkAppendEvent(b *testing.B) {
	ns := benchEngine(b, SyncNever).Namespace("bench")
	payload := json.RawMessage(`{"input":{"query":"refund policy"},"output":{"hits":3}}`)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := ns.AppendEvent(ctx, EventInput{Type: "tool_call", Tool: "search", Session: "s1", Status: "ok", Payload: payload}); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkOpenNamespace measures what a restart costs: opening a namespace
// and rebuilding every index. from=log replays the whole log (snapshots off,
// as before they existed); from=snapshot loads the snapshot written at
// shutdown; from=snapshot+1000 loads a snapshot and replays the 1,000
// records written after it.
func BenchmarkOpenNamespace(b *testing.B) {
	for _, size := range []int{10_000, 50_000} {
		for _, from := range []string{"log", "snapshot", "snapshot+1000"} {
			b.Run(fmt.Sprintf("memories=%d/from=%s", size, from), func(b *testing.B) {
				dir := b.TempDir()
				opts := benchOptions(dir, SyncNever)
				if from == "log" {
					opts.SnapshotEvery = -1
				}
				e, err := Open(opts)
				if err != nil {
					b.Fatal(err)
				}
				tail := 0
				if from == "snapshot+1000" {
					tail = 1000
				}
				fill(b, e.Namespace("bench"), size-tail)
				e.Close()
				if tail > 0 {
					// The tail is written with snapshots off, so that nothing
					// covers it.
					opts.SnapshotEvery = -1
					if e, err = Open(opts); err != nil {
						b.Fatal(err)
					}
					fill(b, e.Namespace("bench"), tail)
					e.Close()
				}
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					e, err := Open(opts)
					if err != nil {
						b.Fatal(err)
					}
					if st := mustStats(b, e.Namespace("bench")); st.Memories != size {
						b.Fatalf("recovered %d memories, want %d", st.Memories, size)
					}
					e.Close()
				}
			})
		}
	}
}

// BenchmarkOpenNamespaceWithHistory is the case snapshots exist for: a
// namespace whose log is much longer than what it holds, here 10,000
// memories each rewritten 9 times (100,000 records). Replaying the log costs
// the whole history; a snapshot costs what the namespace holds now.
func BenchmarkOpenNamespaceWithHistory(b *testing.B) {
	const size, rewrites = 10_000, 9
	for _, from := range []string{"log", "snapshot"} {
		b.Run("from="+from, func(b *testing.B) {
			opts := benchOptions(b.TempDir(), SyncNever)
			if from == "log" {
				opts.SnapshotEvery = -1
			}
			e, err := Open(opts)
			if err != nil {
				b.Fatal(err)
			}
			ns := e.Namespace("bench")
			r := rand.New(rand.NewSource(1))
			ids := make([]string, size)
			for i := range ids {
				m, err := ns.AddMemory(ctx, MemoryInput{Content: benchText(r, 20)})
				if err != nil {
					b.Fatal(err)
				}
				ids[i] = m.ID
			}
			for k := 0; k < rewrites; k++ {
				for _, id := range ids {
					text := benchText(r, 20)
					if _, err := ns.UpdateMemory(ctx, MemoryPatch{ID: id, Content: &text}); err != nil {
						b.Fatal(err)
					}
				}
			}
			e.Close()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				e, err := Open(opts)
				if err != nil {
					b.Fatal(err)
				}
				if st := mustStats(b, e.Namespace("bench")); st.Memories != size {
					b.Fatalf("recovered %d memories, want %d", st.Memories, size)
				}
				e.Close()
			}
		})
	}
}

// BenchmarkSnapshot measures writing one snapshot, during which writes to
// the namespace wait for the state to be encoded (reads do not).
func BenchmarkSnapshot(b *testing.B) {
	for _, size := range []int{10_000, 50_000} {
		b.Run(fmt.Sprintf("memories=%d", size), func(b *testing.B) {
			opts := benchOptions(b.TempDir(), SyncNever)
			opts.SnapshotEvery = -1
			e, err := Open(opts)
			if err != nil {
				b.Fatal(err)
			}
			defer e.Close()
			ns := e.Namespace("bench")
			fill(b, ns, size)
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				b.StopTimer()
				if _, err := ns.AppendEvent(ctx, EventInput{Type: "tick"}); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
				if _, err := ns.Compact(); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkEntities measures the two entity operations that look at every
// entity of a type: resolving a name that does not exist yet (which compares
// it with all existing names to report possible duplicates) and listing.
func BenchmarkEntities(b *testing.B) {
	for _, size := range []int{1_000, 10_000, 50_000} {
		e := benchEngine(b, SyncNever)
		ns := e.Namespace("bench")
		r := rand.New(rand.NewSource(1))
		// Entities are created by mentioning them, 200 to a write. (Creating
		// them one by one through ResolveEntity would itself look at every
		// existing name each time.)
		for done := 0; done < size; {
			var batch []EventInput
			for ; len(batch) < 200 && done < size; done++ {
				name := fmt.Sprintf("%s %s %d", benchWords[r.Intn(len(benchWords))], benchWords[r.Intn(len(benchWords))], done)
				batch = append(batch, EventInput{Type: "seen", Entities: []EntityRef{{Type: "customer", Name: name}}})
			}
			if _, err := ns.AppendEvents(ctx, batch); err != nil {
				b.Fatal(err)
			}
		}
		b.Run(fmt.Sprintf("resolve_unknown/%d", size), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				if _, err := ns.ResolveEntity(ctx, EntityResolve{Type: "customer", Name: "no such customer", Create: ptr(false)}); err != nil {
					b.Fatal(err)
				}
			}
		})
		b.Run(fmt.Sprintf("list_page/%d", size), func(b *testing.B) {
			reader, err := ns.Read(AsOf{})
			if err != nil {
				b.Fatal(err)
			}
			for i := 0; i < b.N; i++ {
				if _, err := reader.ListEntities(EntityQuery{Type: "customer", Limit: 50}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func mustStats(b *testing.B, ns *Namespace) NamespaceStats {
	b.Helper()
	r, err := ns.Read(AsOf{})
	if err != nil {
		b.Fatal(err)
	}
	st, err := r.Stats()
	if err != nil {
		b.Fatal(err)
	}
	return st
}
