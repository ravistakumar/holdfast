package vector

import (
	"fmt"
	"math"
	"runtime"
	"sort"
	"sync"
	"sync/atomic"
)

// DefaultMinTrain is the number of vectors from which IVF searches
// approximately. Below it every search is an exact scan, which at this size
// takes about a millisecond.
const DefaultMinTrain = 20_000

// Config chooses how an IVF index searches.
type Config struct {
	// Exact turns the approximate search off: every search scans every
	// vector, at any size.
	Exact bool
	// MinTrain is the number of vectors from which the index clusters them
	// and searches only the clusters nearest the query. Zero means
	// DefaultMinTrain.
	MinTrain int
}

// IVF is an inverted-file vector index: the vectors are split into clusters
// around centroids, and a search scans only the clusters whose centroids are
// nearest the query.
//
// A search reads clusters nearest first and stops as soon as no cluster left
// can hold anything better than what it has (each cluster knows how far it
// extends), so where the vectors cluster, as embeddings of texts on a range
// of topics do, results are exact and only a few percent of the vectors are
// read. Where they do not cluster, a search stops after reading half of them
// and the result is approximate: on unclustered noise it finds about 97% of
// the true top ten. A filtered search is always exact.
//
// The clustering is learned from the vectors themselves (k-means), lazily:
// the first search after the index reaches Config.MinTrain vectors learns it,
// and so does the first search after the number of vectors has doubled or
// halved since. Until then, and always below MinTrain or with Config.Exact,
// a search scans everything and is exact. Learning it takes a fraction of a
// second at tens of thousands of vectors; searches that arrive meanwhile use
// the previous clustering, or scan everything.
//
// Concurrency: Upsert, Restore and Delete must not run concurrently with
// anything else, as with Flat. Search, Get, Has and Len may run concurrently
// with each other; Search may replace the clustering while they do, which is
// why the clustering is published through an atomic pointer.
type IVF struct {
	dims     int
	minTrain int
	exact    bool
	p        atomic.Pointer[partition]
	training sync.Mutex // one search learns the clustering at a time
}

// partition is one clustering of the vectors. Writers change it in place
// (they run alone); a search that learns a new clustering builds a new
// partition and swaps it in.
type partition struct {
	centroids []float32 // nlist rows of dims; nil when not clustered
	lists     []*Flat   // the vectors of each cluster; one list when not clustered
	// reach is, per cluster, the lowest similarity between its centroid and
	// any vector ever put in it: how far the cluster extends. It never
	// shrinks on delete, which only makes it more cautious.
	reach     []float32
	where     map[string]int32
	n         int
	trainedAt int // vectors when the clustering was learned; 0 if never
}

var _ Index = (*IVF)(nil)

// NewIVF returns an empty index for vectors of the given dimensionality.
func NewIVF(dims int, cfg Config) *IVF {
	ix := &IVF{dims: dims, minTrain: cfg.MinTrain, exact: cfg.Exact}
	if ix.minTrain <= 0 {
		ix.minTrain = DefaultMinTrain
	}
	ix.p.Store(&partition{lists: []*Flat{NewFlat(dims)}, where: make(map[string]int32)})
	return ix
}

// Dims returns the dimensionality every vector must have.
func (ix *IVF) Dims() int { return ix.dims }

// Len returns the number of vectors stored.
func (ix *IVF) Len() int { return ix.p.Load().n }

// Clusters returns how many clusters the vectors are split into: 1 until the
// index has learned a clustering.
func (ix *IVF) Clusters() int { return len(ix.p.Load().lists) }

// Has reports whether a vector is stored under id.
func (ix *IVF) Has(id string) bool {
	_, ok := ix.p.Load().where[id]
	return ok
}

// Get returns a copy of the stored vector for id.
func (ix *IVF) Get(id string) ([]float32, bool) {
	p := ix.p.Load()
	c, ok := p.where[id]
	if !ok {
		return nil, false
	}
	return p.lists[c].Get(id)
}

// Upsert stores a unit-length copy of v under id.
func (ix *IVF) Upsert(id string, v []float32) error {
	if len(v) != ix.dims {
		return fmt.Errorf("vector has %d dimensions, index has %d", len(v), ix.dims)
	}
	ix.put(id, Normalize(v))
	return nil
}

// Restore stores v under id exactly as given, like Flat.Restore.
func (ix *IVF) Restore(id string, v []float32) error {
	if len(v) != ix.dims {
		return fmt.Errorf("vector has %d dimensions, index has %d", len(v), ix.dims)
	}
	ix.put(id, v)
	return nil
}

func (ix *IVF) put(id string, unit []float32) {
	p := ix.p.Load()
	c := p.nearest(unit, ix.dims)
	if p.centroids != nil {
		if s := dot(unit, p.centroids[int(c)*ix.dims:(int(c)+1)*ix.dims]); s < p.reach[c] {
			p.reach[c] = s
		}
	}
	if old, ok := p.where[id]; ok {
		if old == c {
			p.lists[c].Restore(id, unit)
			return
		}
		p.lists[old].Delete(id)
		p.n--
	}
	p.lists[c].Restore(id, unit)
	p.where[id] = c
	p.n++
}

// Delete removes id and reports whether it was present.
func (ix *IVF) Delete(id string) bool {
	p := ix.p.Load()
	c, ok := p.where[id]
	if !ok {
		return false
	}
	p.lists[c].Delete(id)
	delete(p.where, id)
	p.n--
	return true
}

// nearest returns the cluster whose centroid is most similar to v; ties go
// to the lower index. Without a clustering it is the only list.
func (p *partition) nearest(v []float32, dims int) int32 {
	best, bestScore := int32(0), float32(math.Inf(-1))
	for c := 0; c*dims < len(p.centroids); c++ {
		if s := dot(v, p.centroids[c*dims:(c+1)*dims]); s > bestScore {
			best, bestScore = int32(c), s
		}
	}
	return best
}

// Search returns the k vectors most similar to q, best first, ties broken by
// ID. Above the training size it reads the clusters nearest q, and keeps
// reading further ones until it has found k vectors that allow accepts, so
// a selective filter costs more reading but never returns fewer results than
// there are matches.
func (ix *IVF) Search(q []float32, k int, allow func(id string) bool) []Hit {
	if k <= 0 || len(q) != ix.dims {
		return nil
	}
	p := ix.current()
	if p.n == 0 {
		return nil
	}
	q = Normalize(q)
	hits := newCollector(k, allow)
	if p.centroids == nil || ix.exact || p.n < ix.minTrain {
		for _, f := range p.lists {
			hits.scan(f, q)
		}
		return hits.result()
	}
	// Read clusters nearest first. A cluster whose centroid is at angle a
	// from q and which extends to angle r around it holds nothing closer to
	// q than angle a-r (the triangle inequality on the sphere), so once the
	// k-th best hit beats that bound for every cluster left, the result is
	// exact and the search stops. Where the vectors do not cluster, bounds
	// stay loose; the budget then stops the search after reading a share of
	// the vectors, and only then is the result approximate. A filtered
	// search has no budget: stopping early would cost it recall for little
	// gain, since it reads the vectors that pass the filter anyway.
	order, bound := p.plan(q, ix.dims)
	left := make([]float32, len(order)+1) // best bound among order[i:]
	left[len(order)] = -2
	for i := len(order) - 1; i >= 0; i-- {
		left[i] = max(left[i+1], bound[order[i]])
	}
	budget := max(p.n/budgetDiv, 4*k)
	read := 0
	for i, c := range order {
		if hits.full() {
			if left[i]+boundSlack < hits.floor() {
				break // nothing left can enter the result: it is exact
			}
			if allow == nil && read >= budget {
				break
			}
			if bound[c]+boundSlack < hits.floor() {
				continue
			}
		}
		hits.scan(p.lists[c], q)
		read += len(p.lists[c].ids)
	}
	return hits.result()
}

// plan orders the clusters by how similar their centroids are to q, and
// bounds, for each, the highest similarity to q any vector in it can have.
func (p *partition) plan(q []float32, dims int) (order []int, bound []float32) {
	nlist := len(p.lists)
	scores := make([]float32, nlist)
	bound = make([]float32, nlist)
	order = make([]int, nlist)
	for c := range order {
		order[c] = c
		scores[c] = dot(q, p.centroids[c*dims:(c+1)*dims])
		gap := angle(scores[c]) - angle(p.reach[c])
		bound[c] = 1
		if gap > 0 {
			bound[c] = float32(math.Cos(gap))
		}
	}
	sort.Slice(order, func(i, j int) bool {
		if scores[order[i]] != scores[order[j]] {
			return scores[order[i]] > scores[order[j]]
		}
		return order[i] < order[j]
	})
	return order, bound
}

// angle is the angle between two unit vectors whose dot product is s.
func angle(s float32) float64 {
	return math.Acos(math.Max(-1, math.Min(1, float64(s))))
}

// boundSlack absorbs float32 rounding in the bounds, so that pruning never
// drops a vector that rounding made look a hair worse than it is.
const boundSlack = 1e-4

// budgetDiv sets the share of the vectors (1/budgetDiv) a search reads at
// most before it settles for what it has. It only matters where the vectors
// do not cluster, since elsewhere the bounds stop the search much sooner.
// Half keeps recall@10 at 0.95 even on unclustered noise; see TestIVFRecall.
const budgetDiv = 2

// current returns the partition a search should use, learning a new
// clustering first if one is due and no other search is already learning it.
func (ix *IVF) current() *partition {
	p := ix.p.Load()
	if ix.exact || p.n < ix.minTrain {
		return p
	}
	due := p.centroids == nil || p.n >= 2*p.trainedAt || 2*p.n <= p.trainedAt
	if !due || !ix.training.TryLock() {
		return p
	}
	defer ix.training.Unlock()
	if p = ix.p.Load(); p.centroids == nil || p.n >= 2*p.trainedAt || 2*p.n <= p.trainedAt {
		p = cluster(p, ix.dims)
		ix.p.Store(p)
	}
	return p
}

// Clustering parameters. nlist grows with the square root of the number of
// vectors, the usual rule for IVF; k-means runs on a sample of trainSample
// vectors per cluster for kmeansRounds rounds, which is plenty for placing
// centroids that only have to route queries.
const (
	trainSample  = 40
	kmeansRounds = 8
	maxLists     = 4096
)

// cluster learns a clustering of the vectors in p and returns a new partition
// holding them. It reads p but does not change it. The result depends only on
// the set of vectors, not on the order they arrived in or on the machine:
// vectors are taken in ID order and every sum is made in that order.
func cluster(p *partition, dims int) *partition {
	ids := make([]string, 0, p.n)
	for id := range p.where {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	vec := func(id string) []float32 {
		f := p.lists[p.where[id]]
		i := f.pos[id]
		return f.rows[i*dims : (i+1)*dims]
	}

	nlist := min(max(int(math.Sqrt(float64(len(ids)))), 1), maxLists)
	step := max(1, len(ids)/(trainSample*nlist))
	var sample [][]float32
	for i := 0; i < len(ids); i += step {
		sample = append(sample, vec(ids[i]))
	}
	nlist = min(nlist, len(sample))

	// Seed with sample points spread evenly through the ID order, then
	// refine. Centroids are kept at unit length (spherical k-means), since
	// similarity is the dot product of unit vectors.
	centroids := make([]float32, nlist*dims)
	for c := 0; c < nlist; c++ {
		copy(centroids[c*dims:], sample[c*len(sample)/nlist])
	}
	assign := make([]int32, len(sample))
	sums := make([]float64, nlist*dims)
	counts := make([]int, nlist)
	for round := 0; round < kmeansRounds; round++ {
		assignAll(sample, centroids, dims, assign)
		clear(sums)
		clear(counts)
		for i, v := range sample {
			c := int(assign[i])
			counts[c]++
			row := sums[c*dims : (c+1)*dims]
			for d, x := range v {
				row[d] += float64(x)
			}
		}
		for c := 0; c < nlist; c++ {
			if counts[c] == 0 {
				continue // an empty cluster keeps its centroid
			}
			mean := make([]float32, dims)
			for d := range mean {
				mean[d] = float32(sums[c*dims+d])
			}
			copy(centroids[c*dims:], Normalize(mean))
		}
	}

	all := make([][]float32, len(ids))
	for i, id := range ids {
		all[i] = vec(id)
	}
	where := make([]int32, len(ids))
	assignAll(all, centroids, dims, where)
	np := &partition{centroids: centroids, lists: make([]*Flat, nlist), where: make(map[string]int32, len(ids)), n: len(ids), trainedAt: len(ids)}
	for c := range np.lists {
		np.lists[c] = NewFlat(dims)
	}
	np.reach = make([]float32, nlist)
	for c := range np.reach {
		np.reach[c] = 1
	}
	for i, id := range ids {
		c := where[i]
		np.lists[c].Restore(id, all[i])
		np.where[id] = c
		if s := dot(all[i], centroids[int(c)*dims:(int(c)+1)*dims]); s < np.reach[c] {
			np.reach[c] = s
		}
	}
	return np
}

// assignAll sets out[i] to the cluster nearest vs[i], spreading the work over
// the available cores. Each result depends only on its own vector, so the
// split does not affect the outcome.
func assignAll(vs [][]float32, centroids []float32, dims int, out []int32) {
	p := &partition{centroids: centroids}
	workers := min(runtime.GOMAXPROCS(0), max(1, len(vs)/256))
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(lo, hi int) {
			defer wg.Done()
			for i := lo; i < hi; i++ {
				out[i] = p.nearest(vs[i], dims)
			}
		}(w*len(vs)/workers, (w+1)*len(vs)/workers)
	}
	wg.Wait()
}
