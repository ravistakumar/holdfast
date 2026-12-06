// Package vector holds the vector index used for semantic search.
//
// Flat is the only implementation today: an exact, brute-force scan over
// unit-length vectors. It is simple, has perfect recall, and is fast enough
// for the namespace sizes a single agent or user produces (tens of thousands
// of vectors). Index is the seam where an approximate index (HNSW, IVF, a
// disk-based graph) plugs in later. Because every vector also lives in the
// write-ahead log, an index is a cache: it can be rebuilt or replaced without
// migrating data.
package vector

import (
	"container/heap"
	"fmt"
	"math"
	"sort"
)

// Hit is one search result. Score is cosine similarity, in [-1, 1].
type Hit struct {
	ID    string
	Score float32
}

// Index is the contract a vector index implementation must satisfy.
// Implementations are not safe for concurrent use; the engine guards them
// with the namespace lock.
type Index interface {
	// Dims returns the dimensionality every vector must have.
	Dims() int
	// Len returns the number of vectors stored.
	Len() int
	// Upsert stores v under id, replacing any previous vector.
	Upsert(id string, v []float32) error
	// Delete removes id and reports whether it was present.
	Delete(id string) bool
	// Has reports whether a vector is stored under id.
	Has(id string) bool
	// Get returns a copy of the stored (unit-length) vector.
	Get(id string) ([]float32, bool)
	// Search returns the k vectors most similar to q, best first. When allow
	// is non-nil only IDs for which it returns true are considered, so
	// filters are applied before ranking rather than after.
	Search(q []float32, k int, allow func(id string) bool) []Hit
}

// Flat is an exact vector index backed by one contiguous slab of float32s.
type Flat struct {
	dims int
	ids  []string
	rows []float32 // row i is rows[i*dims : (i+1)*dims]
	pos  map[string]int
}

var _ Index = (*Flat)(nil)

// NewFlat returns an empty index for vectors of the given dimensionality.
func NewFlat(dims int) *Flat {
	return &Flat{dims: dims, pos: make(map[string]int)}
}

// Dims returns the dimensionality every vector must have.
func (f *Flat) Dims() int { return f.dims }

// Len returns the number of vectors stored.
func (f *Flat) Len() int { return len(f.ids) }

// Upsert stores a unit-length copy of v under id.
func (f *Flat) Upsert(id string, v []float32) error {
	if len(v) != f.dims {
		return fmt.Errorf("vector has %d dimensions, index has %d", len(v), f.dims)
	}
	unit := Normalize(v)
	if i, ok := f.pos[id]; ok {
		copy(f.rows[i*f.dims:], unit)
		return nil
	}
	f.pos[id] = len(f.ids)
	f.ids = append(f.ids, id)
	f.rows = append(f.rows, unit...)
	return nil
}

// Restore stores v under id exactly as given, without normalizing it. It is
// for reloading vectors that Get returned from an index of the same kind (a
// snapshot), so that a reloaded index is bit for bit the one that was saved:
// normalizing an already normalized vector can change its last bits.
func (f *Flat) Restore(id string, v []float32) error {
	if len(v) != f.dims {
		return fmt.Errorf("vector has %d dimensions, index has %d", len(v), f.dims)
	}
	if i, ok := f.pos[id]; ok {
		copy(f.rows[i*f.dims:], v)
		return nil
	}
	f.pos[id] = len(f.ids)
	f.ids = append(f.ids, id)
	f.rows = append(f.rows, v...)
	return nil
}

// Delete removes id and reports whether it was present. The last row is moved
// into the freed slot so the slab stays dense.
func (f *Flat) Delete(id string) bool {
	i, ok := f.pos[id]
	if !ok {
		return false
	}
	last := len(f.ids) - 1
	if i != last {
		copy(f.rows[i*f.dims:(i+1)*f.dims], f.rows[last*f.dims:])
		f.ids[i] = f.ids[last]
		f.pos[f.ids[i]] = i
	}
	f.ids = f.ids[:last]
	f.rows = f.rows[:last*f.dims]
	delete(f.pos, id)
	return true
}

// Has reports whether a vector is stored under id.
func (f *Flat) Has(id string) bool {
	_, ok := f.pos[id]
	return ok
}

// Get returns a copy of the stored vector for id.
func (f *Flat) Get(id string) ([]float32, bool) {
	i, ok := f.pos[id]
	if !ok {
		return nil, false
	}
	out := make([]float32, f.dims)
	copy(out, f.rows[i*f.dims:])
	return out, true
}

// Search returns the k vectors most similar to q, best first. Ties are broken
// by ID so results are deterministic.
func (f *Flat) Search(q []float32, k int, allow func(id string) bool) []Hit {
	if k <= 0 || len(q) != f.dims || len(f.ids) == 0 {
		return nil
	}
	q = Normalize(q)
	c := newCollector(k, allow)
	c.scan(f, q)
	return c.result()
}

// collector keeps the k best hits a search has seen, with the worst of them
// on top of a heap, so each vector costs one comparison once it is full. It
// asks allow only about a vector that would make it into the k best: a filter
// is far more expensive than a dot product, and most vectors never come
// close.
type collector struct {
	k     int
	allow func(id string) bool
	worst worstFirst
}

func newCollector(k int, allow func(id string) bool) *collector {
	return &collector{k: k, allow: allow, worst: make(worstFirst, 0, k)}
}

// full reports whether the collector holds k hits.
func (c *collector) full() bool { return len(c.worst) == c.k }

// floor is the score of the worst hit kept. Only meaningful when full.
func (c *collector) floor() float32 { return c.worst[0].Score }

func (c *collector) offer(id string, score float32) {
	hit := Hit{ID: id, Score: score}
	if c.full() && !better(hit, c.worst[0]) {
		return
	}
	if c.allow != nil && !c.allow(id) {
		return
	}
	if !c.full() {
		heap.Push(&c.worst, hit)
		return
	}
	c.worst[0] = hit
	heap.Fix(&c.worst, 0)
}

// scan offers every vector of f.
func (c *collector) scan(f *Flat, q []float32) {
	for i, id := range f.ids {
		c.offer(id, dot(q, f.rows[i*f.dims:(i+1)*f.dims]))
	}
}

// result returns the hits kept, best first, ties broken by ID.
func (c *collector) result() []Hit {
	out := []Hit(c.worst)
	sort.Slice(out, func(i, j int) bool { return better(out[i], out[j]) })
	return out
}

// better reports whether a ranks ahead of b.
func better(a, b Hit) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	return a.ID < b.ID
}

type worstFirst []Hit

func (h worstFirst) Len() int           { return len(h) }
func (h worstFirst) Less(i, j int) bool { return better(h[j], h[i]) }
func (h worstFirst) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *worstFirst) Push(x any)        { *h = append(*h, x.(Hit)) }
func (h *worstFirst) Pop() any {
	old := *h
	n := len(old)
	x := old[n-1]
	*h = old[:n-1]
	return x
}

// dot returns the dot product of two equal-length vectors. The loop is
// unrolled four ways, which lets the compiler keep four independent sums in
// registers. This is the hot path of search.
func dot(a, b []float32) float32 {
	b = b[:len(a)] // one bounds check here instead of one per element
	var s0, s1, s2, s3 float32
	n := len(a) &^ 3
	for i := 0; i < n; i += 4 {
		s0 += a[i] * b[i]
		s1 += a[i+1] * b[i+1]
		s2 += a[i+2] * b[i+2]
		s3 += a[i+3] * b[i+3]
	}
	for i := n; i < len(a); i++ {
		s0 += a[i] * b[i]
	}
	return s0 + s1 + s2 + s3
}

// Dot returns the dot product of a and b, which for unit-length vectors is
// their cosine similarity. Vectors of different lengths score zero.
func Dot(a, b []float32) float32 {
	if len(a) != len(b) {
		return 0
	}
	return dot(a, b)
}

// Normalize returns a unit-length copy of v, so that a dot product between two
// normalized vectors is their cosine similarity. A zero vector is returned as
// a zero vector.
func Normalize(v []float32) []float32 {
	out := make([]float32, len(v))
	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum == 0 {
		return out
	}
	inv := float32(1 / math.Sqrt(sum))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}

// Validate reports an error if v is empty or contains NaN or infinity, which
// would poison every similarity it takes part in.
func Validate(v []float32) error {
	if len(v) == 0 {
		return fmt.Errorf("vector is empty")
	}
	for i, x := range v {
		if math.IsNaN(float64(x)) || math.IsInf(float64(x), 0) {
			return fmt.Errorf("vector element %d is not a finite number", i)
		}
	}
	return nil
}
