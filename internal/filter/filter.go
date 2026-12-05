// Package filter implements the query filter language shared by every
// Holdfast operation that accepts a `filter` argument.
//
// The syntax is the widely known MongoDB subset, so people and language
// models can write it without reading documentation:
//
//	{"project": "atlas"}                             field equals value
//	{"priority": {"$gte": 2, "$lt": 5}}              comparisons, ANDed
//	{"tags": "urgent"}                               array contains value
//	{"status": {"$in": ["open", "blocked"]}}         any of
//	{"owner.team": "infra"}                          nested field
//	{"$or": [{"a": 1}, {"b": {"$exists": true}}]}    logical operators
//
// A filter is parsed once, which reports mistakes up front with a message
// that names the offending key, and then matched against many documents.
package filter

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// maxDepth bounds how deeply $and, $or and $not may nest.
const maxDepth = 8

// Operators lists the supported operators, for use in error messages and
// documentation.
const Operators = "$eq $ne $gt $gte $lt $lte $in $nin $exists $and $or $not"

// Filter is a parsed filter. A nil *Filter matches every document.
type Filter struct{ root node }

type node interface {
	match(doc map[string]any) bool
}

// Parse validates raw and returns a Filter. An empty or nil map yields a nil
// Filter, which matches everything.
func Parse(raw map[string]any) (*Filter, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	root, err := parseObject(raw, 0)
	if err != nil {
		return nil, err
	}
	return &Filter{root: root}, nil
}

// Match reports whether doc satisfies the filter. A nil document is treated
// as an empty one.
func (f *Filter) Match(doc map[string]any) bool {
	if f == nil {
		return true
	}
	return f.root.match(doc)
}

type andNode []node

func (n andNode) match(doc map[string]any) bool {
	for _, c := range n {
		if !c.match(doc) {
			return false
		}
	}
	return true
}

type orNode []node

func (n orNode) match(doc map[string]any) bool {
	for _, c := range n {
		if c.match(doc) {
			return true
		}
	}
	return false
}

type notNode struct{ inner node }

func (n notNode) match(doc map[string]any) bool { return !n.inner.match(doc) }

func parseObject(raw map[string]any, depth int) (node, error) {
	if depth > maxDepth {
		return nil, errors.New("filter is nested too deeply")
	}
	keys := make([]string, 0, len(raw))
	for k := range raw {
		keys = append(keys, k)
	}
	sort.Strings(keys) // deterministic error messages

	var nodes andNode
	for _, key := range keys {
		value := raw[key]
		switch {
		case key == "$and" || key == "$or":
			list, ok := value.([]any)
			if !ok || len(list) == 0 {
				return nil, fmt.Errorf("%s must be a non-empty array of filter objects", key)
			}
			subs := make([]node, 0, len(list))
			for i, item := range list {
				obj, ok := item.(map[string]any)
				if !ok {
					return nil, fmt.Errorf("%s[%d] must be a filter object", key, i)
				}
				sub, err := parseObject(obj, depth+1)
				if err != nil {
					return nil, err
				}
				subs = append(subs, sub)
			}
			if key == "$and" {
				nodes = append(nodes, andNode(subs))
			} else {
				nodes = append(nodes, orNode(subs))
			}
		case key == "$not":
			obj, ok := value.(map[string]any)
			if !ok {
				return nil, errors.New("$not must be a filter object")
			}
			sub, err := parseObject(obj, depth+1)
			if err != nil {
				return nil, err
			}
			nodes = append(nodes, notNode{inner: sub})
		case strings.HasPrefix(key, "$"):
			return nil, fmt.Errorf("unknown operator %q at the top level of a filter; use a field name, or one of $and, $or, $not", key)
		default:
			field, err := parseField(key, value)
			if err != nil {
				return nil, err
			}
			nodes = append(nodes, field)
		}
	}
	if len(nodes) == 1 {
		return nodes[0], nil
	}
	return nodes, nil
}

// fieldNode tests one field against one or more conditions, all of which must
// hold.
type fieldNode struct {
	path  string
	parts []string
	conds []cond
}

type cond struct {
	op   string
	arg  any
	list []any // for $in and $nin
}

func parseField(path string, value any) (node, error) {
	f := &fieldNode{path: path, parts: strings.Split(path, ".")}

	obj, isObject := value.(map[string]any)
	if !isObject || !hasOperator(obj) {
		// A plain value, including a plain object, means equality.
		f.conds = []cond{{op: "$eq", arg: value}}
		return f, nil
	}

	ops := make([]string, 0, len(obj))
	for k := range obj {
		ops = append(ops, k)
	}
	sort.Strings(ops)
	for _, op := range ops {
		arg := obj[op]
		switch op {
		case "$eq", "$ne":
			f.conds = append(f.conds, cond{op: op, arg: arg})
		case "$gt", "$gte", "$lt", "$lte":
			if _, isNum := toFloat(arg); !isNum {
				if _, isStr := arg.(string); !isStr {
					return nil, fmt.Errorf("field %q: %s needs a number or a string", path, op)
				}
			}
			f.conds = append(f.conds, cond{op: op, arg: arg})
		case "$in", "$nin":
			list, ok := arg.([]any)
			if !ok {
				return nil, fmt.Errorf("field %q: %s needs an array", path, op)
			}
			f.conds = append(f.conds, cond{op: op, list: list})
		case "$exists":
			if _, ok := arg.(bool); !ok {
				return nil, fmt.Errorf("field %q: $exists needs true or false", path)
			}
			f.conds = append(f.conds, cond{op: op, arg: arg})
		default:
			if !strings.HasPrefix(op, "$") {
				return nil, fmt.Errorf("field %q mixes operators with the plain key %q; to match an object exactly, do not use operators inside it", path, op)
			}
			return nil, fmt.Errorf("field %q: unknown operator %q; supported operators are %s", path, op, Operators)
		}
	}
	return f, nil
}

func hasOperator(obj map[string]any) bool {
	for k := range obj {
		if strings.HasPrefix(k, "$") {
			return true
		}
	}
	return false
}

func (f *fieldNode) match(doc map[string]any) bool {
	value, found := lookup(doc, f.path, f.parts)
	for _, c := range f.conds {
		if !c.holds(value, found) {
			return false
		}
	}
	return true
}

// holds reports whether one condition is satisfied by a field's value.
func (c cond) holds(value any, found bool) bool {
	switch c.op {
	case "$exists":
		return found == c.arg.(bool)
	case "$eq":
		return matches(value, found, c.arg)
	case "$ne":
		return !matches(value, found, c.arg)
	case "$in":
		for _, want := range c.list {
			if matches(value, found, want) {
				return true
			}
		}
		return false
	case "$nin":
		for _, want := range c.list {
			if matches(value, found, want) {
				return false
			}
		}
		return true
	default: // $gt, $gte, $lt, $lte
		if !found {
			return false
		}
		order, comparable := compare(value, c.arg)
		if !comparable {
			return false
		}
		switch c.op {
		case "$gt":
			return order > 0
		case "$gte":
			return order >= 0
		case "$lt":
			return order < 0
		default:
			return order <= 0
		}
	}
}

// matches implements equality. Two rules go beyond plain equality, both
// borrowed from MongoDB because they match what people expect:
//   - a null operand matches a field that is null or missing;
//   - a field holding an array matches if any element equals the operand,
//     which is what makes {"tags": "urgent"} work.
func matches(value any, found bool, want any) bool {
	if want == nil {
		return !found || value == nil
	}
	if !found {
		return false
	}
	if equal(value, want) {
		return true
	}
	if list, ok := value.([]any); ok {
		for _, item := range list {
			if equal(item, want) {
				return true
			}
		}
	}
	return false
}

func equal(a, b any) bool {
	// Strings and booleans are most of what metadata holds; compare them
	// directly instead of through reflection, which is the slow path.
	switch x := a.(type) {
	case string:
		y, ok := b.(string)
		return ok && x == y
	case bool:
		y, ok := b.(bool)
		return ok && x == y
	}
	if fa, ok := toFloat(a); ok {
		fb, ok := toFloat(b)
		return ok && fa == fb
	}
	return reflect.DeepEqual(a, b)
}

// compare orders two scalars. Numbers compare numerically and strings
// lexicographically, which also orders RFC 3339 UTC timestamps correctly.
// Values of different kinds are not comparable.
func compare(a, b any) (order int, comparable bool) {
	if fa, ok := toFloat(a); ok {
		fb, ok := toFloat(b)
		if !ok {
			return 0, false
		}
		switch {
		case fa < fb:
			return -1, true
		case fa > fb:
			return 1, true
		}
		return 0, true
	}
	sa, ok := a.(string)
	if !ok {
		return 0, false
	}
	sb, ok := b.(string)
	if !ok {
		return 0, false
	}
	return strings.Compare(sa, sb), true
}

// toFloat widens any numeric type to float64. Documents decoded from JSON
// hold float64, but callers embedding the engine may pass Go integers.
func toFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int8:
		return float64(n), true
	case int16:
		return float64(n), true
	case int32:
		return float64(n), true
	case int64:
		return float64(n), true
	case uint:
		return float64(n), true
	case uint8:
		return float64(n), true
	case uint16:
		return float64(n), true
	case uint32:
		return float64(n), true
	case uint64:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		return f, err == nil
	}
	return 0, false
}

// lookup resolves a field path. A key that literally contains dots wins over
// the nested interpretation, so both {"a.b": 1} and {"a": {"b": 1}} documents
// are reachable with the path "a.b".
func lookup(doc map[string]any, path string, parts []string) (any, bool) {
	if v, ok := doc[path]; ok {
		return v, true
	}
	if len(parts) < 2 {
		return nil, false
	}
	var cur any = doc
	for _, part := range parts {
		obj, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		cur, ok = obj[part]
		if !ok {
			return nil, false
		}
	}
	return cur, true
}
