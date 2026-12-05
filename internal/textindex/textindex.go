// Package textindex is a small in-memory inverted index with BM25 ranking.
//
// It gives memory search its keyword half: exact terms, identifiers, names and
// numbers that embeddings tend to blur. Like the vector index it is a cache
// over the write-ahead log and is rebuilt on startup.
package textindex

import (
	"container/heap"
	"math"
	"sort"
	"unicode"
)

// BM25 parameters. These are the conventional defaults: k1 controls how fast
// repeated terms saturate, b how strongly long documents are penalized.
const (
	k1 = 1.2
	b  = 0.75
)

// maxTokenBytes drops pathological tokens such as base64 blobs, which would
// bloat the index and never be searched for.
const maxTokenBytes = 64

// Hit is one search result.
type Hit struct {
	ID    string
	Score float64
}

type doc struct {
	length int            // number of tokens
	terms  map[string]int // term frequency, kept so the document can be removed
}

// Index is an inverted index over documents identified by string IDs. It is
// not safe for concurrent use; the engine guards it with the namespace lock.
type Index struct {
	docs     map[string]doc
	postings map[string]map[string]int // term -> document ID -> term frequency
	totalLen int
}

// New returns an empty index.
func New() *Index {
	return &Index{docs: make(map[string]doc), postings: make(map[string]map[string]int)}
}

// Len returns the number of documents indexed.
func (ix *Index) Len() int { return len(ix.docs) }

// Analyzed is a text broken into terms, ready to be indexed. Analyzing is
// the expensive half of indexing and needs no index, so callers that index
// many texts at once can do it in parallel.
type Analyzed struct {
	length int
	terms  map[string]int
}

// Analyze breaks text into the terms Upsert would index.
func Analyze(text string) Analyzed {
	tokens := Tokenize(text)
	terms := make(map[string]int, len(tokens))
	for _, t := range tokens {
		terms[t]++
	}
	return Analyzed{length: len(tokens), terms: terms}
}

// Upsert indexes text under id, replacing any previous version.
func (ix *Index) Upsert(id, text string) { ix.UpsertAnalyzed(id, Analyze(text)) }

// UpsertAnalyzed indexes a text that Analyze has already broken into terms.
// The index keeps the terms, so a must not be used again.
func (ix *Index) UpsertAnalyzed(id string, a Analyzed) {
	ix.Delete(id)
	terms := a.terms
	for t, tf := range terms {
		p := ix.postings[t]
		if p == nil {
			p = make(map[string]int)
			ix.postings[t] = p
		}
		p[id] = tf
	}
	ix.docs[id] = doc{length: a.length, terms: terms}
	ix.totalLen += a.length
}

// Delete removes id from the index.
func (ix *Index) Delete(id string) {
	d, ok := ix.docs[id]
	if !ok {
		return
	}
	for t := range d.terms {
		p := ix.postings[t]
		delete(p, id)
		if len(p) == 0 {
			delete(ix.postings, t)
		}
	}
	ix.totalLen -= d.length
	delete(ix.docs, id)
}

// Search returns the k documents that best match query by BM25, best first.
// When allow is non-nil only IDs for which it returns true are considered.
// Documents that share no term with the query are never returned.
func (ix *Index) Search(query string, k int, allow func(id string) bool) []Hit {
	if k <= 0 || len(ix.docs) == 0 {
		return nil
	}
	n := float64(len(ix.docs))
	avgLen := float64(ix.totalLen) / n

	// allowed remembers the caller's verdict on each document, so a filter
	// is evaluated once per document and not once per matching term.
	var allowed map[string]bool
	if allow != nil {
		allowed = make(map[string]bool)
	}
	seen := make(map[string]bool)
	scores := make(map[string]float64)
	for _, term := range Tokenize(query) {
		if seen[term] {
			continue
		}
		seen[term] = true
		postings := ix.postings[term]
		if len(postings) == 0 {
			continue
		}
		df := float64(len(postings))
		// The +1 inside the log keeps IDF positive even for terms that occur
		// in most documents.
		idf := math.Log(1 + (n-df+0.5)/(df+0.5))
		for id, tf := range postings {
			if allowed != nil {
				ok, known := allowed[id]
				if !known {
					ok = allow(id)
					allowed[id] = ok
				}
				if !ok {
					continue
				}
			}
			f := float64(tf)
			norm := 1 - b + b*float64(ix.docs[id].length)/avgLen
			scores[id] += idf * f * (k1 + 1) / (f + k1*norm)
		}
	}
	return topK(scores, k)
}

// topK returns the k best-scoring documents, best first, ties broken by ID.
// A query made of common words scores most of the index, so it keeps a heap
// of k instead of sorting every scored document.
func topK(scores map[string]float64, k int) []Hit {
	worst := make(worstFirst, 0, min(k, len(scores)))
	for id, s := range scores {
		h := Hit{ID: id, Score: s}
		if len(worst) < k {
			heap.Push(&worst, h)
		} else if better(h, worst[0]) {
			worst[0] = h
			heap.Fix(&worst, 0)
		}
	}
	hits := []Hit(worst)
	sort.Slice(hits, func(i, j int) bool { return better(hits[i], hits[j]) })
	return hits
}

// better reports whether a ranks ahead of b.
func better(a, b Hit) bool {
	if a.Score != b.Score {
		return a.Score > b.Score
	}
	return a.ID < b.ID
}

// worstFirst is a heap of hits with the worst on top.
type worstFirst []Hit

func (h worstFirst) Len() int           { return len(h) }
func (h worstFirst) Less(i, j int) bool { return better(h[j], h[i]) }
func (h worstFirst) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *worstFirst) Push(x any)        { *h = append(*h, x.(Hit)) }
func (h *worstFirst) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// Tokenize splits text into lowercase terms. Letters and digits form words;
// everything else separates them. Characters from scripts written without
// spaces (Chinese, Japanese, Korean) become one term each, so those languages
// are searchable without a dictionary.
func Tokenize(text string) []string {
	var out []string
	var word []rune
	flush := func() {
		if len(word) > 0 {
			if s := string(word); len(s) <= maxTokenBytes {
				out = append(out, s)
			}
			word = word[:0]
		}
	}
	for _, r := range text {
		switch {
		case isUnspaced(r):
			flush()
			out = append(out, string(r))
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			word = append(word, unicode.ToLower(r))
		default:
			flush()
		}
	}
	flush()
	return out
}

func isUnspaced(r rune) bool {
	return unicode.Is(unicode.Han, r) || unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) || unicode.Is(unicode.Hangul, r)
}
