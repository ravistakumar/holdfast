package embed

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"

	"github.com/ravistakumar/holdfast/internal/textindex"
)

// DefaultHashDims is the vector size used by Hash when none is given.
const DefaultHashDims = 256

// Hash is a deterministic, dependency-free embedder based on feature hashing.
//
// Each text is broken into features (words, adjacent word pairs, and the
// character trigrams of each word) and every feature is hashed into one of
// Dims buckets with a pseudo-random sign. Texts that share words, phrases or
// word stems end up with similar vectors. Character trigrams give tolerance
// for inflections and typos: "deploy", "deployed" and "deployment" overlap.
//
// What Hash cannot do is relate different words with the same meaning. It
// does not know that "car" and "automobile" are close. It exists so that
// Holdfast is useful with zero configuration; configure a model-backed
// embedder for semantic search.
type Hash struct {
	dims int
}

// NewHash returns a Hash embedder. A dims of zero or less means
// DefaultHashDims.
func NewHash(dims int) *Hash {
	if dims <= 0 {
		dims = DefaultHashDims
	}
	return &Hash{dims: dims}
}

// ID names the vector space. The "v1" changes if the feature scheme does,
// because that would make old and new vectors incomparable.
func (h *Hash) ID() string { return fmt.Sprintf("hash-v1:%d", h.dims) }

// Dims returns the vector dimensionality.
func (h *Hash) Dims() int { return h.dims }

// Embed returns one unit-length vector per text.
func (h *Hash) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = h.embed(t)
	}
	return out, nil
}

// Feature weights. A word counts fully and a word pair a little less. The
// character trigrams of one word together carry the same weight as the word
// itself: each gets trigramWeight/sqrt(n), so the block of n trigrams has
// length trigramWeight no matter how long the word is. Two inflections of one
// word then score around 0.2 to 0.3, unrelated words near zero, and identical
// words exactly one.
const (
	wordWeight    = 1.0
	bigramWeight  = 0.6
	trigramWeight = 1.0
)

func (h *Hash) embed(text string) []float32 {
	v := make([]float32, h.dims)

	var words []string
	for _, w := range textindex.Tokenize(text) {
		if !stopwords[w] {
			words = append(words, w)
		}
	}
	for i, w := range words {
		h.add(v, "w:"+w, wordWeight)
		if i > 0 {
			h.add(v, "b:"+words[i-1]+" "+w, bigramWeight)
		}
		// Pad with boundary markers so prefixes and suffixes are features too.
		runes := []rune("^" + w + "$")
		if n := len(runes) - 2; n > 0 {
			each := float32(trigramWeight / math.Sqrt(float64(n)))
			for j := 0; j+3 <= len(runes); j++ {
				h.add(v, "c:"+string(runes[j:j+3]), each)
			}
		}
	}

	var sum float64
	for _, x := range v {
		sum += float64(x) * float64(x)
	}
	if sum > 0 {
		inv := float32(1 / math.Sqrt(sum))
		for i := range v {
			v[i] *= inv
		}
	}
	return v
}

// add hashes one feature into the vector. The bucket comes from the low bits
// of the hash and the sign from the top bit, so that unrelated features which
// collide in a bucket cancel out on average instead of piling up.
func (h *Hash) add(v []float32, feature string, weight float32) {
	f := fnv.New64a()
	f.Write([]byte(feature))
	sum := f.Sum64()
	if sum>>63 == 1 {
		weight = -weight
	}
	v[sum%uint64(h.dims)] += weight
}

// stopwords are common English function words. They carry no topical signal
// and, without the corpus statistics a keyword index has, would make every
// English sentence look somewhat similar to every other.
var stopwords = map[string]bool{
	"a": true, "an": true, "and": true, "are": true, "as": true, "at": true,
	"be": true, "been": true, "but": true, "by": true, "did": true, "do": true,
	"does": true, "for": true, "from": true, "had": true, "has": true,
	"have": true, "he": true, "her": true, "his": true, "how": true, "i": true,
	"in": true, "is": true, "it": true, "its": true, "me": true, "my": true,
	"of": true, "on": true, "or": true, "our": true, "she": true, "so": true,
	"that": true, "the": true, "their": true, "them": true, "they": true,
	"this": true, "to": true, "was": true, "we": true, "were": true,
	"what": true, "when": true, "where": true, "which": true, "who": true,
	"why": true, "will": true, "with": true, "you": true, "your": true,
}
