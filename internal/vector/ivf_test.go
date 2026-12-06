package vector

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ravistakumar/holdfast/embed"
)

// clustered returns n unit vectors around topics random centres, the shape
// real embeddings have: texts about the same thing sit close together.
func clustered(r *rand.Rand, n, dims, topics int, spread float64) [][]float32 {
	centres := make([][]float32, topics)
	for i := range centres {
		centres[i] = randomUnit(r, dims)
	}
	out := make([][]float32, n)
	for i := range out {
		c := centres[r.Intn(topics)]
		v := make([]float32, dims)
		for d := range v {
			v[d] = c[d] + float32(r.NormFloat64()*spread)
		}
		out[i] = Normalize(v)
	}
	return out
}

func randomUnit(r *rand.Rand, dims int) []float32 {
	v := make([]float32, dims)
	for d := range v {
		v[d] = float32(r.NormFloat64())
	}
	return Normalize(v)
}

// recall is the share of the exact top k that the index also returned.
func recall(exact, approx []Hit) float64 {
	want := map[string]bool{}
	for _, h := range exact {
		want[h.ID] = true
	}
	got := 0
	for _, h := range approx {
		if want[h.ID] {
			got++
		}
	}
	return float64(got) / float64(len(exact))
}

func fillBoth(t testing.TB, vs [][]float32, cfg Config) (*Flat, *IVF) {
	t.Helper()
	flat, ivf := NewFlat(len(vs[0])), NewIVF(len(vs[0]), cfg)
	for i, v := range vs {
		id := fmt.Sprintf("v%06d", i)
		if err := flat.Upsert(id, v); err != nil {
			t.Fatal(err)
		}
		if err := ivf.Upsert(id, v); err != nil {
			t.Fatal(err)
		}
	}
	return flat, ivf
}

func meanRecall(flat *Flat, ivf *IVF, queries [][]float32, k int, allow func(string) bool) float64 {
	total := 0.0
	for _, q := range queries {
		total += recall(flat.Search(q, k, allow), ivf.Search(q, k, allow))
	}
	return total / float64(len(queries))
}

// nested returns n unit vectors around subtopics of topics: the shape
// embeddings of texts on a range of subjects have.
func nested(r *rand.Rand, n, dims, topics, subs int) [][]float32 {
	var leaves [][]float32
	for i := 0; i < topics; i++ {
		c := randomUnit(r, dims)
		for j := 0; j < subs; j++ {
			v := make([]float32, dims)
			for d := range v {
				v[d] = c[d] + float32(r.NormFloat64()*0.04)
			}
			leaves = append(leaves, Normalize(v))
		}
	}
	out := make([][]float32, n)
	for i := range out {
		c := leaves[r.Intn(len(leaves))]
		v := make([]float32, dims)
		for d := range v {
			v[d] = c[d] + float32(r.NormFloat64()*0.03)
		}
		out[i] = Normalize(v)
	}
	return out
}

// Where the vectors cluster, the bounds make search exact; where they do not
// (noise around a few hundred centres, the hardest case for any clustering
// index), the read budget keeps recall high. Deeper searches, as hybrid
// search makes, do as well. BenchmarkIVF prints the same at 50,000 vectors.
func TestIVFRecall(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	all := nested(r, 12_050, 64, 40, 15)
	shapes := []struct {
		name    string
		vs, qs  [][]float32
		atLeast float64
	}{
		{"clustered", all[:12_000], all[12_000:], 1},
		{"noise", clustered(r, 12_000, 64, 150, 0.16), clustered(r, 50, 64, 150, 0.16), 0.93},
	}
	for _, sh := range shapes {
		flat, ivf := fillBoth(t, sh.vs, Config{MinTrain: 5_000})
		for _, k := range []int{10, 50} {
			got := meanRecall(flat, ivf, sh.qs, k, nil)
			t.Logf("%s: recall@%d = %.3f", sh.name, k, got)
			if got < sh.atLeast {
				t.Errorf("%s: recall@%d = %.3f, want at least %.2f", sh.name, k, got, sh.atLeast)
			}
		}
		if ivf.p.Load().centroids == nil {
			t.Fatalf("%s: the index never clustered", sh.name)
		}
	}
}

// A filter that accepts few vectors must not starve the result: the search
// keeps reading clusters until it has k matches, or has read them all.
func TestIVFSelectiveFilterStillFindsK(t *testing.T) {
	r := rand.New(rand.NewSource(2))
	vs := clustered(r, 6_000, 32, 50, 0.1)
	flat, ivf := fillBoth(t, vs, Config{MinTrain: 1_000})
	rare := func(id string) bool { return id[len(id)-2:] == "07" } // 1 in 100
	for _, q := range clustered(r, 20, 32, 50, 0.1) {
		want, got := flat.Search(q, 10, rare), ivf.Search(q, 10, rare)
		if len(got) != len(want) {
			t.Fatalf("got %d hits, want %d", len(got), len(want))
		}
		for _, h := range got {
			if !rare(h.ID) {
				t.Fatalf("hit %s does not pass the filter", h.ID)
			}
		}
	}
	// Filtered searches have no read budget, so they are exact even on
	// vectors that do not cluster.
	noise := clustered(r, 6_000, 32, 60, 0.2)
	flat, ivf = fillBoth(t, noise, Config{MinTrain: 1_000})
	half := func(id string) bool { return id[len(id)-1]%2 == 0 }
	for _, q := range clustered(r, 20, 32, 60, 0.2) {
		if want, got := fmt.Sprint(flat.Search(q, 10, half)), fmt.Sprint(ivf.Search(q, 10, half)); want != got {
			t.Fatalf("a filtered search is not exact\nexact %s\nivf   %s", want, got)
		}
	}
	none := func(string) bool { return false }
	if hits := ivf.Search(vs[0], 10, none); len(hits) != 0 {
		t.Fatalf("a filter that accepts nothing returned %v", hits)
	}
}

// Below the training size, and with Exact at any size, results are exactly
// the brute-force ones.
func TestIVFIsExactWhereItSaysSo(t *testing.T) {
	r := rand.New(rand.NewSource(3))
	vs := clustered(r, 3_000, 16, 40, 0.2)
	queries := clustered(r, 30, 16, 40, 0.2)
	for name, cfg := range map[string]Config{
		"below training size": {MinTrain: 5_000},
		"exact":               {MinTrain: 100, Exact: true},
	} {
		flat, ivf := fillBoth(t, vs, cfg)
		for _, q := range queries {
			if a, b := fmt.Sprint(flat.Search(q, 20, nil)), fmt.Sprint(ivf.Search(q, 20, nil)); a != b {
				t.Fatalf("%s: results differ from an exact scan\nexact %s\nivf   %s", name, a, b)
			}
		}
		if ivf.p.Load().centroids != nil {
			t.Fatalf("%s: the index clustered", name)
		}
	}
}

// Writes after clustering land in the right cluster and replace or remove
// what was there; Get and Has see every change.
func TestIVFUpdatesAfterClustering(t *testing.T) {
	r := rand.New(rand.NewSource(4))
	vs := clustered(r, 4_000, 24, 30, 0.1)
	_, ivf := fillBoth(t, vs, Config{MinTrain: 1_000})
	ivf.Search(vs[0], 1, nil) // learn the clustering
	if ivf.p.Load().centroids == nil {
		t.Fatal("the index did not cluster")
	}

	moved := randomUnit(r, 24)
	ivf.Upsert("v000001", moved) // replace with a vector somewhere else
	if hits := ivf.Search(moved, 1, nil); len(hits) != 1 || hits[0].ID != "v000001" {
		t.Fatalf("an updated vector is not found where it now is: %v", hits)
	}
	if got, _ := ivf.Get("v000001"); fmt.Sprint(got) != fmt.Sprint(moved) {
		t.Fatal("Get returns the old vector")
	}
	ivf.Delete("v000002")
	if ivf.Has("v000002") || ivf.Len() != 3_999 {
		t.Fatalf("delete: has %v, len %d", ivf.Has("v000002"), ivf.Len())
	}
	for _, h := range ivf.Search(vs[2], 50, nil) {
		if h.ID == "v000002" {
			t.Fatal("a deleted vector was returned")
		}
	}
	ivf.Upsert("new", vs[3])
	if hits := ivf.Search(vs[3], 2, nil); len(hits) != 2 || (hits[0].ID != "new" && hits[1].ID != "new") {
		t.Fatalf("a vector added after clustering is not found: %v", hits)
	}
}

// The clustering depends on the set of vectors, not on the order they were
// added in, so two processes holding the same vectors answer the same way.
func TestIVFClusteringIgnoresInsertionOrder(t *testing.T) {
	r := rand.New(rand.NewSource(5))
	vs := clustered(r, 3_000, 16, 20, 0.15)
	a, b := NewIVF(16, Config{MinTrain: 1_000}), NewIVF(16, Config{MinTrain: 1_000})
	for i := range vs {
		a.Upsert(fmt.Sprintf("v%06d", i), vs[i])
		j := len(vs) - 1 - i
		b.Upsert(fmt.Sprintf("v%06d", j), vs[j])
	}
	for _, q := range clustered(r, 20, 16, 20, 0.15) {
		if x, y := fmt.Sprint(a.Search(q, 10, nil)), fmt.Sprint(b.Search(q, 10, nil)); x != y {
			t.Fatalf("same vectors, different answers:\n%s\n%s", x, y)
		}
	}
}

// The clustering is learned again once the index has doubled.
func TestIVFRelearnsAsItGrows(t *testing.T) {
	r := rand.New(rand.NewSource(6))
	vs := clustered(r, 4_500, 16, 20, 0.15)
	ivf := NewIVF(16, Config{MinTrain: 1_000})
	for i, v := range vs[:2_000] {
		ivf.Upsert(fmt.Sprintf("v%06d", i), v)
	}
	ivf.Search(vs[0], 1, nil)
	if got := ivf.p.Load().trainedAt; got != 2_000 {
		t.Fatalf("trained at %d, want 2000", got)
	}
	for i, v := range vs[2_000:] {
		ivf.Upsert(fmt.Sprintf("v%06d", 2_000+i), v)
	}
	ivf.Search(vs[0], 1, nil)
	if got := ivf.p.Load().trainedAt; got != 4_500 {
		t.Fatalf("trained at %d after doubling, want 4500", got)
	}
}

// hashVectors embeds n pseudo-sentences of the given length with the
// built-in hash embedder (256 dimensions), over the same vocabulary as the
// engine benchmarks: the vectors Holdfast holds when no model is configured.
func hashVectors(tb testing.TB, r *rand.Rand, n, words int) [][]float32 {
	tb.Helper()
	vocab := strings.Fields(`deploy staging cluster token expired rotate secret database migration index
		customer invoice refund billing retry timeout latency cache queue worker schedule report summary
		meeting decision prefers typescript golang python review merge branch release rollback incident
		alert dashboard metric trace error warning config feature flag experiment user account login
		session payment order shipment address email phone calendar reminder task project milestone`)
	texts := make([]string, n)
	for i := range texts {
		w := make([]string, words)
		for j := range w {
			w[j] = vocab[r.Intn(len(vocab))]
		}
		texts[i] = strings.Join(w, " ")
	}
	vs, err := embed.NewHash(0).Embed(context.Background(), texts)
	if err != nil {
		tb.Fatal(err)
	}
	return vs
}

// BenchmarkIVF compares the index with an exact scan at 50,000 vectors of
// three shapes, and logs the recall and the time the first search spends
// learning the clustering. docs/benchmarks.md quotes it.
func BenchmarkIVF(b *testing.B) {
	r := rand.New(rand.NewSource(1))
	const n = 50_000
	all := nested(r, n+100, 256, 100, 20)
	for _, sh := range []struct {
		name   string
		vs, qs [][]float32
	}{
		{"clustered", all[:n], all[n:]},
		{"noise", clustered(r, n, 256, 400, 0.08), clustered(r, 100, 256, 400, 0.08)},
		{"hash", hashVectors(b, r, n, 20), hashVectors(b, r, 100, 6)},
	} {
		flat, ivf := fillBoth(b, sh.vs, Config{})
		queries := sh.qs
		start := time.Now()
		ivf.Search(queries[0], 10, nil) // the first search learns the clustering
		b.Logf("%s n=%d clustering learned in %v", sh.name, n, time.Since(start).Round(time.Millisecond))
		b.Logf("%s n=%d recall@10=%.3f recall@50=%.3f", sh.name, n, meanRecall(flat, ivf, queries, 10, nil), meanRecall(flat, ivf, queries, 50, nil))
		b.Run(fmt.Sprintf("%s/n=%d/flat", sh.name, n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				flat.Search(queries[i%len(queries)], 10, nil)
			}
		})
		b.Run(fmt.Sprintf("%s/n=%d/ivf", sh.name, n), func(b *testing.B) {
			for i := 0; i < b.N; i++ {
				ivf.Search(queries[i%len(queries)], 10, nil)
			}
		})
	}
}

// Searches run concurrently under the namespace's read lock, and the first
// ones after the index grows learn the clustering while others search.
func TestIVFConcurrentSearchesWhileClustering(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	vs := clustered(r, 3_000, 16, 20, 0.15)
	flat, ivf := fillBoth(t, vs, Config{MinTrain: 1_000})
	want := fmt.Sprint(flat.Search(vs[5], 1, nil))
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				if got := fmt.Sprint(ivf.Search(vs[5], 1, nil)); got != want {
					t.Errorf("nearest to a stored vector: got %s, want %s", got, want)
					return
				}
				ivf.Get("v000001")
				ivf.Has("v000002")
			}
		}()
	}
	wg.Wait()
}

// Exactness rests on one property: no vector in a cluster is more similar to
// the query than the bound plan gives for that cluster. Check it for every
// vector, after clustering and after later writes widened some clusters.
func TestIVFBoundsHoldForEveryVector(t *testing.T) {
	r := rand.New(rand.NewSource(8))
	vs := clustered(r, 4_000, 32, 25, 0.12)
	_, ivf := fillBoth(t, vs, Config{MinTrain: 1_000})
	ivf.Search(vs[0], 1, nil)
	queries := clustered(r, 30, 32, 25, 0.12)
	for i := 0; i < 300; i++ { // written after clustering, anywhere
		v := randomUnit(r, 32)
		ivf.Upsert(fmt.Sprintf("late%03d", i), v)
		if i%20 == 0 {
			queries = append(queries, v) // right on top of an outlier
		}
	}
	p := ivf.p.Load()
	for _, q := range queries {
		_, bound := p.plan(q, 32)
		for c, f := range p.lists {
			for i := range f.ids {
				if s := dot(q, f.rows[i*32:(i+1)*32]); s > bound[c]+boundSlack {
					t.Fatalf("cluster %d holds %s at similarity %v, above its bound %v", c, f.ids[i], s, bound[c])
				}
			}
		}
	}
}
