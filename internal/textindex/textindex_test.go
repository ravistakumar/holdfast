package textindex

import (
	"fmt"
	"strings"
	"testing"
)

func ids(hits []Hit) string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.ID
	}
	return strings.Join(out, ",")
}

func TestTokenize(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"Hello, World!", "hello world"},
		{"text-embedding-3-small v2", "text embedding 3 small v2"},
		{"snake_case and CamelCase", "snake case and camelcase"},
		{"  spaces\tand\nnewlines  ", "spaces and newlines"},
		{"Zürich café", "zürich café"},
		{"東京に行く", "東 京 に 行 く"},
		{"mixed 東京 text", "mixed 東 京 text"},
		{"", ""},
		{"!!!", ""},
		{"keep " + strings.Repeat("x", 200) + " short", "keep short"},
	} {
		if got := strings.Join(Tokenize(tc.in), " "); got != tc.want {
			t.Errorf("Tokenize(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSearchRanking(t *testing.T) {
	ix := New()
	ix.Upsert("deploy", "Deploy the API service with the blue green rollout script")
	ix.Upsert("rollback", "Rollback procedure for a failed deploy of the API")
	ix.Upsert("lunch", "The team prefers ramen for lunch on Fridays")
	ix.Upsert("deploy-many", "deploy deploy deploy checklist")

	// Only documents sharing a term are returned.
	if got := ids(ix.Search("ramen", 10, nil)); got != "lunch" {
		t.Errorf("ramen -> %s", got)
	}
	if got := ix.Search("kubernetes", 10, nil); len(got) != 0 {
		t.Errorf("unknown term returned %v", got)
	}

	// A document matching both terms outranks documents matching one.
	hits := ix.Search("rollback deploy", 10, nil)
	if len(hits) != 3 || hits[0].ID != "rollback" {
		t.Errorf("rollback deploy -> %s", ids(hits))
	}

	// Queries are case-insensitive and repeated query terms count once.
	a, b := ix.Search("DEPLOY", 10, nil), ix.Search("deploy deploy deploy", 10, nil)
	if ids(a) != ids(b) || a[0].Score != b[0].Score {
		t.Errorf("case or repetition changed results: %s vs %s", ids(a), ids(b))
	}

	// Rare terms weigh more than common ones: "ramen" appears once in the
	// corpus, "the" in most documents.
	rare, common := ix.Search("ramen", 1, nil), ix.Search("the", 1, nil)
	if rare[0].Score <= common[0].Score {
		t.Errorf("rare term scored %.3f, common term %.3f", rare[0].Score, common[0].Score)
	}

	// k and the allow filter both apply.
	if got := ix.Search("deploy", 1, nil); len(got) != 1 {
		t.Errorf("k=1 returned %d hits", len(got))
	}
	only := ix.Search("deploy", 10, func(id string) bool { return id == "rollback" })
	if ids(only) != "rollback" {
		t.Errorf("filtered search -> %s", ids(only))
	}
}

func TestUpsertReplacesAndDeleteRemoves(t *testing.T) {
	ix := New()
	ix.Upsert("a", "alpha beta")
	ix.Upsert("b", "beta gamma")

	ix.Upsert("a", "delta") // replace
	if got := ids(ix.Search("alpha", 10, nil)); got != "" {
		t.Errorf("stale term still matches: %s", got)
	}
	if got := ids(ix.Search("delta", 10, nil)); got != "a" {
		t.Errorf("delta -> %s", got)
	}
	if got := ids(ix.Search("beta", 10, nil)); got != "b" {
		t.Errorf("beta -> %s", got)
	}

	ix.Delete("b")
	ix.Delete("missing") // no-op
	if ix.Len() != 1 {
		t.Errorf("Len = %d, want 1", ix.Len())
	}
	if got := ix.Search("beta gamma", 10, nil); len(got) != 0 {
		t.Errorf("deleted document still matches: %v", got)
	}

	ix.Delete("a")
	if ix.Len() != 0 || len(ix.postings) != 0 || ix.totalLen != 0 {
		t.Errorf("index not empty after deleting everything: %d docs, %d terms, %d tokens",
			ix.Len(), len(ix.postings), ix.totalLen)
	}
	if got := ix.Search("delta", 10, nil); got != nil {
		t.Errorf("empty index returned %v", got)
	}
}

func TestDeterministicOrderOnTies(t *testing.T) {
	ix := New()
	for i := 9; i >= 0; i-- {
		ix.Upsert(fmt.Sprintf("doc%d", i), "identical text")
	}
	want := "doc0,doc1,doc2,doc3,doc4"
	for run := 0; run < 5; run++ {
		if got := ids(ix.Search("identical", 5, nil)); got != want {
			t.Fatalf("run %d: %s, want %s", run, got, want)
		}
	}
}

// Search keeps only the best k while scoring, so it must return exactly what
// ranking every scored document and cutting the list would: same hits, same
// order, ties broken by ID. It also asks the filter once per document, however
// many query terms that document matches.
func TestTopKMatchesFullRanking(t *testing.T) {
	ix := New()
	words := []string{"alpha", "beta", "gamma", "delta", "eps"}
	for i := 0; i < 300; i++ {
		// Few distinct texts, so many documents tie on score.
		ix.Upsert(fmt.Sprintf("d%03d", i), strings.Join(words[:1+i%4], " ")+" "+words[i%5])
	}
	calls := map[string]int{}
	allow := func(id string) bool { calls[id]++; return id[len(id)-1] != '7' }
	all := ix.Search("alpha beta gamma eps", 1000, allow)
	for id, n := range calls {
		if n != 1 {
			t.Fatalf("filter asked %d times about %s", n, id)
		}
	}
	for i := 1; i < len(all); i++ {
		if !better(all[i-1], all[i]) {
			t.Fatalf("hits %d and %d are out of order: %+v %+v", i-1, i, all[i-1], all[i])
		}
	}
	for _, k := range []int{1, 7, 50, len(all), len(all) + 5} {
		got := ix.Search("alpha beta gamma eps", k, allow)
		want := all[:min(k, len(all))]
		if ids(got) != ids(want) {
			t.Fatalf("k=%d: got %s, want %s", k, ids(got), ids(want))
		}
	}
}
