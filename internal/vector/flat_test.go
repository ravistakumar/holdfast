package vector

import (
	"fmt"
	"math"
	"math/rand"
	"sort"
	"testing"
)

func ids(hits []Hit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.ID
	}
	return out
}

func TestSearchRanksByCosine(t *testing.T) {
	f := NewFlat(3)
	must(t, f.Upsert("same", []float32{2, 0, 0}))       // same direction, different length
	must(t, f.Upsert("near", []float32{1, 1, 0}))       // 45 degrees away
	must(t, f.Upsert("orthogonal", []float32{0, 0, 5})) // unrelated
	must(t, f.Upsert("opposite", []float32{-1, 0, 0}))

	hits := f.Search([]float32{1, 0, 0}, 10, nil)
	want := []string{"same", "near", "orthogonal", "opposite"}
	if fmt.Sprint(ids(hits)) != fmt.Sprint(want) {
		t.Fatalf("order = %v, want %v", ids(hits), want)
	}
	approx(t, hits[0].Score, 1)
	approx(t, hits[1].Score, float32(1/math.Sqrt2))
	approx(t, hits[2].Score, 0)
	approx(t, hits[3].Score, -1)

	if top := f.Search([]float32{1, 0, 0}, 2, nil); len(top) != 2 || top[0].ID != "same" || top[1].ID != "near" {
		t.Fatalf("top 2 = %v", ids(top))
	}
}

func TestSearchAppliesFilterBeforeRanking(t *testing.T) {
	f := NewFlat(2)
	must(t, f.Upsert("a", []float32{1, 0}))
	must(t, f.Upsert("b", []float32{0.9, 0.1}))
	must(t, f.Upsert("c", []float32{0, 1}))

	// With k=1 a post-filter would return nothing, because the best match is
	// excluded. A pre-filter returns the best allowed match.
	hits := f.Search([]float32{1, 0}, 1, func(id string) bool { return id != "a" })
	if len(hits) != 1 || hits[0].ID != "b" {
		t.Fatalf("filtered search = %v, want [b]", ids(hits))
	}
}

func TestUpsertReplacesAndDeleteCompacts(t *testing.T) {
	f := NewFlat(2)
	must(t, f.Upsert("a", []float32{1, 0}))
	must(t, f.Upsert("b", []float32{0, 1}))
	must(t, f.Upsert("c", []float32{1, 1}))

	must(t, f.Upsert("a", []float32{0, 3})) // replace: now points the same way as b
	if f.Len() != 3 {
		t.Fatalf("Len = %d after replace, want 3", f.Len())
	}
	got, ok := f.Get("a")
	if !ok || got[0] != 0 || got[1] != 1 {
		t.Fatalf("Get(a) = %v, %v; want the unit vector [0 1]", got, ok)
	}

	if !f.Delete("a") || f.Delete("a") {
		t.Fatal("Delete should report true once, then false")
	}
	if f.Len() != 2 {
		t.Fatalf("Len = %d after delete, want 2", f.Len())
	}
	// "c" was moved into a's slot; both survivors must still be findable.
	for _, id := range []string{"b", "c"} {
		if _, ok := f.Get(id); !ok {
			t.Fatalf("%s lost after delete", id)
		}
	}
	hits := f.Search([]float32{0, 1}, 5, nil)
	if fmt.Sprint(ids(hits)) != "[b c]" {
		t.Fatalf("search after delete = %v", ids(hits))
	}

	f.Delete("c")
	f.Delete("b")
	if f.Len() != 0 || f.Search([]float32{0, 1}, 5, nil) != nil {
		t.Fatal("index should be empty")
	}
}

func TestDimensionMismatch(t *testing.T) {
	f := NewFlat(3)
	if err := f.Upsert("a", []float32{1, 2}); err == nil {
		t.Fatal("Upsert accepted a vector with the wrong dimensionality")
	}
	must(t, f.Upsert("a", []float32{1, 2, 3}))
	if hits := f.Search([]float32{1, 2}, 5, nil); hits != nil {
		t.Fatalf("Search with the wrong dimensionality returned %v", hits)
	}
}

func TestValidateAndNormalize(t *testing.T) {
	if err := Validate(nil); err == nil {
		t.Error("Validate accepted an empty vector")
	}
	if err := Validate([]float32{1, float32(math.NaN())}); err == nil {
		t.Error("Validate accepted NaN")
	}
	if err := Validate([]float32{float32(math.Inf(1))}); err == nil {
		t.Error("Validate accepted infinity")
	}
	if err := Validate([]float32{0.5, -2}); err != nil {
		t.Errorf("Validate rejected a finite vector: %v", err)
	}

	in := []float32{3, 4}
	out := Normalize(in)
	approx(t, out[0], 0.6)
	approx(t, out[1], 0.8)
	if in[0] != 3 {
		t.Error("Normalize modified its input")
	}
	if z := Normalize([]float32{0, 0}); z[0] != 0 || z[1] != 0 {
		t.Errorf("Normalize(zero) = %v", z)
	}
}

// The heap-based top-k must agree with sorting every score.
func TestSearchMatchesBruteForceSort(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	const n, dims, k = 500, 37, 15 // 37 exercises the non-multiple-of-4 tail of dot
	f := NewFlat(dims)
	vecs := make(map[string][]float32, n)
	for i := 0; i < n; i++ {
		v := make([]float32, dims)
		for j := range v {
			v[j] = rng.Float32()*2 - 1
		}
		id := fmt.Sprintf("v%03d", i)
		vecs[id] = Normalize(v)
		must(t, f.Upsert(id, v))
	}
	q := make([]float32, dims)
	for j := range q {
		q[j] = rng.Float32()*2 - 1
	}
	qn := Normalize(q)

	var all []Hit
	for id, v := range vecs {
		var s float32
		for j := range v {
			s += qn[j] * v[j]
		}
		all = append(all, Hit{ID: id, Score: s})
	}
	sort.Slice(all, func(i, j int) bool { return better(all[i], all[j]) })

	got := f.Search(q, k, nil)
	if len(got) != k {
		t.Fatalf("got %d hits, want %d", len(got), k)
	}
	for i := range got {
		if got[i].ID != all[i].ID {
			t.Fatalf("rank %d = %s (%.6f), want %s (%.6f)", i, got[i].ID, got[i].Score, all[i].ID, all[i].Score)
		}
	}
}

func BenchmarkSearch10k(b *testing.B) {
	rng := rand.New(rand.NewSource(1))
	const n, dims = 10_000, 256
	f := NewFlat(dims)
	v := make([]float32, dims)
	for i := 0; i < n; i++ {
		for j := range v {
			v[j] = rng.Float32()*2 - 1
		}
		_ = f.Upsert(fmt.Sprintf("v%d", i), v)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		f.Search(v, 10, nil)
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func approx(t *testing.T, got, want float32) {
	t.Helper()
	if math.Abs(float64(got-want)) > 1e-5 {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// Restore puts back exactly the vector Get returned, without normalizing it
// again, so an index reloaded from a snapshot is the one that was saved.
func TestRestoreKeepsBitsExactly(t *testing.T) {
	src := NewFlat(3)
	if err := src.Upsert("a", []float32{0.1, 0.7, -0.3}); err != nil {
		t.Fatal(err)
	}
	saved, _ := src.Get("a")
	// A vector whose length is not exactly 1 in float32: Upsert would change it.
	odd := []float32{saved[0], saved[1], saved[2] * 1.0000001}

	dst := NewFlat(3)
	if err := dst.Restore("a", odd); err != nil {
		t.Fatal(err)
	}
	got, _ := dst.Get("a")
	for i := range odd {
		if math.Float32bits(got[i]) != math.Float32bits(odd[i]) {
			t.Fatalf("component %d: restored %v, want %v", i, got[i], odd[i])
		}
	}
	if err := dst.Restore("b", []float32{1}); err == nil {
		t.Fatal("Restore accepted a vector of the wrong size")
	}
}
