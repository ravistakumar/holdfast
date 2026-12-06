package filter

import (
	"encoding/json"
	"strings"
	"testing"
)

// parse builds a Filter from JSON text, the form filters arrive in.
func parse(t *testing.T, text string) *Filter {
	t.Helper()
	var raw map[string]any
	if err := json.Unmarshal([]byte(text), &raw); err != nil {
		t.Fatalf("bad test filter %s: %v", text, err)
	}
	f, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse(%s): %v", text, err)
	}
	return f
}

func object(t *testing.T, text string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(text), &doc); err != nil {
		t.Fatalf("bad test document %s: %v", text, err)
	}
	return doc
}

func TestMatch(t *testing.T) {
	doc := `{
		"project": "atlas",
		"priority": 3,
		"score": 0.75,
		"done": false,
		"tags": ["urgent", "backend"],
		"owner": {"team": "infra", "id": 42},
		"note": null,
		"when": "2026-03-01T10:00:00Z",
		"a.b": "literal-dot"
	}`

	for _, tc := range []struct {
		filter string
		want   bool
	}{
		// Equality.
		{`{"project": "atlas"}`, true},
		{`{"project": "zephyr"}`, false},
		{`{"priority": 3}`, true},
		{`{"priority": 3.0}`, true},
		{`{"priority": "3"}`, false},
		{`{"done": false}`, true},
		{`{"done": true}`, false},
		{`{"project": {"$eq": "atlas"}}`, true},
		{`{"project": {"$ne": "atlas"}}`, false},
		{`{"project": {"$ne": "zephyr"}}`, true},
		{`{"missing": {"$ne": "x"}}`, true},

		// Several fields are ANDed.
		{`{"project": "atlas", "priority": 3}`, true},
		{`{"project": "atlas", "priority": 4}`, false},

		// Comparisons.
		{`{"priority": {"$gt": 2}}`, true},
		{`{"priority": {"$gt": 3}}`, false},
		{`{"priority": {"$gte": 3}}`, true},
		{`{"priority": {"$lt": 3}}`, false},
		{`{"priority": {"$lte": 3}}`, true},
		{`{"priority": {"$gte": 2, "$lt": 5}}`, true},
		{`{"priority": {"$gte": 4, "$lt": 5}}`, false},
		{`{"score": {"$gt": 0.5}}`, true},
		{`{"when": {"$gte": "2026-01-01T00:00:00Z"}}`, true},
		{`{"when": {"$lt": "2026-01-01T00:00:00Z"}}`, false},
		{`{"project": {"$gt": 1}}`, false}, // different kinds never compare
		{`{"missing": {"$gt": 1}}`, false},

		// Arrays match if any element matches.
		{`{"tags": "urgent"}`, true},
		{`{"tags": "frontend"}`, false},
		{`{"tags": ["urgent", "backend"]}`, true},
		{`{"tags": {"$in": ["frontend", "backend"]}}`, true},
		{`{"tags": {"$nin": ["frontend", "mobile"]}}`, true},
		{`{"tags": {"$nin": ["urgent"]}}`, false},
		{`{"tags": {"$ne": "urgent"}}`, false},

		// $in and $nin on scalars.
		{`{"project": {"$in": ["atlas", "zephyr"]}}`, true},
		{`{"project": {"$in": []}}`, false},
		{`{"project": {"$nin": ["zephyr"]}}`, true},
		{`{"missing": {"$in": ["x"]}}`, false},
		{`{"missing": {"$nin": ["x"]}}`, true},

		// Existence and null.
		{`{"project": {"$exists": true}}`, true},
		{`{"missing": {"$exists": true}}`, false},
		{`{"missing": {"$exists": false}}`, true},
		{`{"note": {"$exists": true}}`, true},
		{`{"note": null}`, true},
		{`{"missing": null}`, true},
		{`{"project": null}`, false},

		// Nested paths, and keys that literally contain a dot.
		{`{"owner.team": "infra"}`, true},
		{`{"owner.id": {"$gte": 40}}`, true},
		{`{"owner.team.name": "infra"}`, false},
		{`{"owner": {"team": "infra", "id": 42}}`, true},
		{`{"owner": {"team": "infra"}}`, false},
		{`{"a.b": "literal-dot"}`, true},

		// Logical operators.
		{`{"$or": [{"project": "zephyr"}, {"priority": 3}]}`, true},
		{`{"$or": [{"project": "zephyr"}, {"priority": 4}]}`, false},
		{`{"$and": [{"project": "atlas"}, {"tags": "backend"}]}`, true},
		{`{"$and": [{"project": "atlas"}, {"tags": "mobile"}]}`, false},
		{`{"$not": {"project": "zephyr"}}`, true},
		{`{"$not": {"project": "atlas"}}`, false},
		{`{"project": "atlas", "$or": [{"done": true}, {"owner.team": "infra"}]}`, true},
		{`{"$or": [{"$and": [{"priority": {"$gt": 5}}]}, {"$not": {"done": true}}]}`, true},
	} {
		if got := parse(t, tc.filter).Match(object(t, doc)); got != tc.want {
			t.Errorf("%s matched = %v, want %v", tc.filter, got, tc.want)
		}
	}
}

func TestNilAndEmpty(t *testing.T) {
	f, err := Parse(nil)
	if err != nil || f != nil {
		t.Fatalf("Parse(nil) = %v, %v; want nil, nil", f, err)
	}
	if !f.Match(map[string]any{"a": 1}) || !f.Match(nil) {
		t.Fatal("a nil filter must match everything")
	}
	if f, _ := Parse(map[string]any{}); f != nil {
		t.Fatal("an empty filter must parse to nil")
	}
	// A real filter against a nil document: fields are simply missing.
	if parse(t, `{"a": 1}`).Match(nil) {
		t.Fatal("nil document matched an equality filter")
	}
	if !parse(t, `{"a": {"$exists": false}}`).Match(nil) {
		t.Fatal("nil document did not match $exists false")
	}
}

func TestGoNumericTypes(t *testing.T) {
	// Callers embedding the engine pass Go values, not decoded JSON.
	f := parse(t, `{"n": {"$gte": 3}, "m": 7}`)
	if !f.Match(map[string]any{"n": int64(3), "m": uint8(7)}) {
		t.Fatal("Go integer types did not match numeric operands")
	}
	if f.Match(map[string]any{"n": 2, "m": 7}) {
		t.Fatal("2 matched $gte 3")
	}
}

func TestParseErrors(t *testing.T) {
	for _, tc := range []struct{ filter, want string }{
		{`{"$nor": []}`, `unknown operator "$nor"`},
		{`{"a": {"$regex": "x"}}`, `unknown operator "$regex"`},
		{`{"a": {"$gt": true}}`, `$gt needs a number or a string`},
		{`{"a": {"$in": "x"}}`, `$in needs an array`},
		{`{"a": {"$exists": 1}}`, `$exists needs true or false`},
		{`{"a": {"$gt": 1, "b": 2}}`, `mixes operators with the plain key "b"`},
		{`{"$or": []}`, `$or must be a non-empty array`},
		{`{"$or": {"a": 1}}`, `$or must be a non-empty array`},
		{`{"$and": [1]}`, `$and[0] must be a filter object`},
		{`{"$not": [1]}`, `$not must be a filter object`},
		{`{"$not":{"$not":{"$not":{"$not":{"$not":{"$not":{"$not":{"$not":{"$not":{"$not":{"a":1}}}}}}}}}}}`, `nested too deeply`},
	} {
		var raw map[string]any
		if err := json.Unmarshal([]byte(tc.filter), &raw); err != nil {
			t.Fatalf("bad test filter %s: %v", tc.filter, err)
		}
		_, err := Parse(raw)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("Parse(%s) error = %v, want it to contain %q", tc.filter, err, tc.want)
		}
	}
}

// Strings and booleans have their own fast comparison; it must agree with
// the general rule that values of different kinds are never equal.
func TestEqualAcrossKinds(t *testing.T) {
	for _, c := range []struct {
		a, b any
		want bool
	}{
		{"x", "x", true}, {"x", "y", false}, {"1", float64(1), false}, {float64(1), "1", false},
		{true, true, true}, {true, false, false}, {true, float64(1), false}, {"true", true, false},
		{float64(2), 2, true}, {nil, nil, true}, {[]any{"a"}, []any{"a"}, true},
	} {
		if got := equal(c.a, c.b); got != c.want {
			t.Errorf("equal(%#v, %#v) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}

// A filter's cost is the number of its conditions times the size of the
// document, so both the conditions and the lists of $in and $nin are
// bounded: an 8 MiB filter must not cost hours of CPU per document.
func TestFilterSizeIsBounded(t *testing.T) {
	parseErr := func(raw map[string]any) error {
		t.Helper()
		_, err := Parse(raw)
		return err
	}
	list := make([]any, MaxListItems+1)
	for i := range list {
		list[i] = float64(i)
	}
	if err := parseErr(map[string]any{"a": map[string]any{"$in": list}}); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Fatalf("$in with %d items: %v", len(list), err)
	}
	if err := parseErr(map[string]any{"a": map[string]any{"$nin": list[:MaxListItems]}}); err != nil {
		t.Fatalf("$nin with %d items: %v", MaxListItems, err)
	}
	conds := make([]any, MaxConditions+1)
	for i := range conds {
		conds[i] = map[string]any{"a": float64(i)}
	}
	if err := parseErr(map[string]any{"$or": conds}); err == nil || !strings.Contains(err.Error(), "conditions") {
		t.Fatalf("%d conditions: %v", len(conds), err)
	}
	if err := parseErr(map[string]any{"$or": conds[:MaxConditions]}); err != nil {
		t.Fatalf("%d conditions: %v", MaxConditions, err)
	}
}

// $in and $nin look their list up instead of scanning it, which must not
// change what they match: $in is exactly the $or of one $eq per item.
func TestInMatchesLikeOrOfEq(t *testing.T) {
	values := []string{`null`, `1`, `1.0`, `-0`, `0`, `"1"`, `"a"`, `true`, `false`, `[1,"a"]`, `[]`, `{"x":1}`, `[[1]]`, `[null]`}
	docs := []string{`{}`}
	for _, v := range values {
		docs = append(docs, `{"f":`+v+`}`)
	}
	lists := [][]string{{`1`}, {`"a"`, `true`}, {`null`}, {`{"x":1}`}, {`[1,"a"]`}, {`[1]`, `0`}, {`"1"`, `false`, `null`}, values}
	for _, items := range lists {
		in := parse(t, `{"f":{"$in":[`+strings.Join(items, ",")+`]}}`)
		nin := parse(t, `{"f":{"$nin":[`+strings.Join(items, ",")+`]}}`)
		ors := make([]string, len(items))
		for i, item := range items {
			ors[i] = `{"f":{"$eq":` + item + `}}`
		}
		or := parse(t, `{"$or":[`+strings.Join(ors, ",")+`]}`)
		for _, d := range docs {
			doc := object(t, d)
			for _, decoded := range []map[string]any{doc, useNumber(t, d)} {
				if got, want := in.Match(decoded), or.Match(decoded); got != want {
					t.Errorf("$in %v on %s = %v, $or of $eq = %v", items, d, got, want)
				}
				if got, want := nin.Match(decoded), !or.Match(decoded); got != want {
					t.Errorf("$nin %v on %s = %v, want %v", items, d, got, want)
				}
			}
		}
	}
}

func useNumber(t *testing.T, text string) map[string]any {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		t.Fatal(err)
	}
	return doc
}
