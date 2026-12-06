package filter

import (
	"encoding/json"
	"testing"
)

// FuzzParseAndMatch parses arbitrary filters, as sent by callers, and runs
// them against arbitrary metadata: a bad filter is an error, never a panic.
//
//	go test -run '^$' -fuzz FuzzParseAndMatch -fuzztime 60s ./internal/filter/
func FuzzParseAndMatch(f *testing.F) {
	f.Add(`{"project": "atlas", "priority": {"$gte": 2}}`, `{"project": "atlas", "priority": 3}`)
	f.Add(`{"$or": [{"a": {"$in": [1, "x", null]}}, {"$not": {"b": {"$exists": true}}}]}`, `{"a": 1, "b": {"c": [1, 2]}}`)
	f.Add(`{"$and": [{"a.b": {"$ne": false}}, {"n": {"$nin": [1.5]}}]}`, `{"a": {"b": true}, "n": 1e308}`)
	f.Fuzz(func(t *testing.T, filterJSON, docJSON string) {
		var raw, doc map[string]any
		if json.Unmarshal([]byte(filterJSON), &raw) != nil || json.Unmarshal([]byte(docJSON), &doc) != nil {
			return
		}
		flt, err := Parse(raw)
		if err != nil {
			return
		}
		flt.Match(doc)
	})
}
