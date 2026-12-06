package api

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/ravistakumar/holdfast/embed"
	"github.com/ravistakumar/holdfast/engine"
)

var ctx = context.Background()

func newService(t *testing.T, opts Options) *Service {
	t.Helper()
	eng, err := engine.Open(engine.Options{Dir: t.TempDir(), Embedder: embed.NewHash(64), Sync: engine.SyncNever})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	return New(eng, opts)
}

// call runs an operation and decodes its result into a generic JSON value,
// exactly as a client on any transport would see it.
func call(t *testing.T, s *Service, c context.Context, op, args string) map[string]any {
	t.Helper()
	res, err := s.Call(c, op, json.RawMessage(args))
	if err != nil {
		t.Fatalf("%s %s: %v", op, args, err)
	}
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatalf("%s: result cannot be encoded: %v", op, err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatalf("%s: result is not a JSON object: %s", op, b)
	}
	return out
}

func callErr(t *testing.T, s *Service, op, args string) *engine.Error {
	t.Helper()
	_, err := s.Call(ctx, op, json.RawMessage(args))
	if err == nil {
		t.Fatalf("%s %s: expected an error", op, args)
	}
	var e *engine.Error
	if !errors.As(err, &e) {
		t.Fatalf("%s: error is %T, want *engine.Error", op, err)
	}
	return e
}

var opName = regexp.MustCompile(`^[a-z]+_[a-z]+$`)

// The registry is the contract. These properties are what make it
// predictable for a model reading a tool list.
func TestRegistryIsWellFormed(t *testing.T) {
	s := newService(t, Options{})
	groups := map[string]bool{}
	for _, g := range Groups {
		groups[g.Name] = true
	}
	core := 0
	for _, op := range s.Operations() {
		if !opName.MatchString(op.Name) {
			t.Errorf("%s: name is not noun_verb", op.Name)
		}
		if !strings.HasPrefix(op.Name, op.Group+"_") || !groups[op.Group] {
			t.Errorf("%s: group %q does not match its name", op.Name, op.Group)
		}
		if op.Title == "" || op.Summary == "" || !strings.HasSuffix(op.Summary, ".") {
			t.Errorf("%s: needs a title and a one-sentence summary", op.Name)
		}
		if op.Core && op.Admin {
			t.Errorf("%s: an admin operation cannot be in the core toolset", op.Name)
		}
		if op.Core {
			core++
		}
		if op.Input.Type != "object" || !op.Input.Closed || op.Output.Type != "object" {
			t.Errorf("%s: arguments must be a closed object and the result an object", op.Name)
		}
		for _, p := range op.Input.Properties {
			if p.Schema.Description == "" {
				t.Errorf("%s: argument %q has no description", op.Name, p.Name)
			}
		}
		if _, err := json.Marshal(op.Input); err != nil {
			t.Errorf("%s: input schema: %v", op.Name, err)
		}
		if _, err := json.Marshal(op.Output); err != nil {
			t.Errorf("%s: output schema: %v", op.Name, err)
		}
		// Operations inside a namespace all accept it, under the same name.
		if op.Name != "namespace_list" && op.Input.Property("namespace") == nil {
			t.Errorf("%s: missing the namespace argument", op.Name)
		}
		// Every read can time travel; no write can.
		_, travels := op.Input.Property("as_of"), op.Input.Property("as_of_seq")
		hasAsOf := op.Input.Property("as_of") != nil && travels != nil
		wantAsOf := op.ReadOnly && op.Name != "namespace_list" && op.Name != "log_read"
		if hasAsOf != wantAsOf {
			t.Errorf("%s: as_of support = %v, want %v", op.Name, hasAsOf, wantAsOf)
		}
	}
	if core < 8 || core > 14 {
		t.Errorf("the core toolset has %d operations; keep it small enough for a tool list", core)
	}
}

func TestSchemaGeneration(t *testing.T) {
	s := newService(t, Options{})
	in := s.Lookup("memory_search").Input
	b, _ := json.Marshal(in)
	var doc struct {
		Type       string
		Properties map[string]struct {
			Type        string
			Description string
			Enum        []string
			Default     any
			Minimum     *float64
			Maximum     *float64
			Format      string
			Items       *struct{ Type string }
		}
		Required             []string
		AdditionalProperties *bool
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Type != "object" || doc.AdditionalProperties == nil || *doc.AdditionalProperties || len(doc.Required) != 0 {
		t.Fatalf("memory_search input: %s", b)
	}
	limit := doc.Properties["limit"]
	if limit.Type != "integer" || limit.Default != float64(10) || *limit.Minimum != 1 || *limit.Maximum != 100 {
		t.Errorf("limit: %+v", limit)
	}
	if mode := doc.Properties["mode"]; strings.Join(mode.Enum, ",") != "hybrid,vector,text,recent" || mode.Default != "hybrid" {
		t.Errorf("mode: %+v", mode)
	}
	if doc.Properties["since"].Format != "date-time" || doc.Properties["vector"].Items.Type != "number" {
		t.Errorf("since/vector: %+v / %+v", doc.Properties["since"], doc.Properties["vector"])
	}
	// Properties are emitted in declaration order: what matters most comes first.
	if !strings.HasPrefix(string(b), `{"type":"object","properties":{"query":`) {
		t.Errorf("properties are not in declaration order: %.80s", b)
	}
	if req := s.Lookup("memory_add").Input.Required; len(req) != 1 || req[0] != "content" {
		t.Errorf("memory_add required = %v", req)
	}
	if req := s.Lookup("state_put").Input.Required; strings.Join(req, ",") != "key,value" {
		t.Errorf("state_put required = %v", req)
	}
}

func TestCallEndToEnd(t *testing.T) {
	s := newService(t, Options{})

	added := call(t, s, ctx, "memory_add", `{"content": "Ada prefers TypeScript for new services", "kind": "preference",
		"metadata": {"team": "platform"}, "entities": [{"type": "person", "name": "Ada"}]}`)
	mem := added["memory"].(map[string]any)
	id := mem["id"].(string)
	if !strings.HasPrefix(id, "mem_") || len(mem["entities"].([]any)) != 1 {
		t.Fatalf("memory_add result: %v", added)
	}
	call(t, s, ctx, "state_put", `{"collection": "tasks", "key": "t1", "value": {"title": "Ship v1", "done": false}}`)
	call(t, s, ctx, "event_append", `{"type": "tool_call", "tool": "grep", "status": "ok", "session": "s1", "payload": {"input": "TODO"}}`)

	found := call(t, s, ctx, "memory_search", `{"query": "which language does Ada like?", "filter": {"team": "platform"}}`)
	if hits := found["memories"].([]any); len(hits) != 1 || hits[0].(map[string]any)["id"] != id || found["mode"] != "hybrid" {
		t.Fatalf("memory_search result: %v", found)
	}
	c := call(t, s, ctx, "context_get", `{"query": "Ada", "collection": "tasks", "session": "s1"}`)
	if len(c["memories"].([]any)) != 1 || len(c["events"].([]any)) != 1 || len(c["state"].([]any)) != 1 || len(c["entities"].([]any)) != 1 {
		t.Fatalf("context_get result: %v", c)
	}

	// Compare-and-swap through the API.
	e := callErr(t, s, "state_put", `{"collection": "tasks", "key": "t1", "value": 1, "if_version": 9}`)
	if e.Code != engine.CodeVersionConflict || e.Details["current_version"] != uint64(1) {
		t.Fatalf("version conflict: %+v", e)
	}
	doc := call(t, s, ctx, "state_put", `{"collection": "tasks", "key": "t1", "value": {"done": true}, "merge": true, "if_version": 1}`)["document"].(map[string]any)
	if doc["version"] != float64(2) || doc["value"].(map[string]any)["title"] != "Ship v1" {
		t.Fatalf("merged document: %v", doc)
	}

	// Time travel through the API.
	past := call(t, s, ctx, "state_get", `{"collection": "tasks", "key": "t1", "as_of_seq": `+jsonNumber(c["seq"])+`}`)["document"].(map[string]any)
	if past["version"] != float64(1) {
		t.Fatalf("as_of_seq read: %v", past)
	}

	// Namespaces: the default applies when none is named, and is isolated from others.
	if other := call(t, s, ctx, "memory_search", `{"namespace": "other"}`); len(other["memories"].([]any)) != 0 {
		t.Fatalf("another namespace sees: %v", other)
	}
	list := call(t, s, ctx, "namespace_list", ``)
	if list["default"] != "default" || len(list["namespaces"].([]any)) != 1 {
		t.Fatalf("namespace_list: %v", list)
	}
	// A transport can pin a connection to a namespace.
	pinned := WithDefaultNamespace(ctx, "pinned")
	call(t, s, pinned, "memory_add", `{"content": "lives in the pinned namespace"}`)
	if st := call(t, s, ctx, "namespace_stats", `{"namespace": "pinned"}`); st["memories"] != float64(1) {
		t.Fatalf("pinned namespace stats: %v", st)
	}

	// Deleting a namespace needs the name twice.
	if e := callErr(t, s, "namespace_delete", `{"namespace": "pinned", "confirm": "oops"}`); e.Code != engine.CodeInvalidArgument {
		t.Fatalf("unconfirmed delete: %+v", e)
	}
	if e := callErr(t, s, "namespace_delete", `{"confirm": "pinned"}`); e.Code != engine.CodeInvalidArgument {
		t.Fatalf("delete without a namespace: %+v", e)
	}
	if del := call(t, s, ctx, "namespace_delete", `{"namespace": "pinned", "confirm": "pinned"}`); del["deleted"] != true {
		t.Fatalf("namespace_delete: %v", del)
	}
}

func jsonNumber(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// Errors are the API's other half: each one should tell the caller how to
// fix the call.
func TestArgumentErrorsAreHelpful(t *testing.T) {
	s := newService(t, Options{})
	for _, tc := range []struct {
		op, args string
		code     engine.Code
		contains string
	}{
		{"memory_serch", `{}`, engine.CodeUnknownOperation, `did you mean "memory_search"`},
		{"memory_add", `{"contnet": "x"}`, engine.CodeInvalidArgument, `unknown field "contnet"; did you mean "content"? Valid fields: content,`},
		{"memory_add", `{"content": "x", "tags": ["a"]}`, engine.CodeInvalidArgument, "Valid fields: content, kind, metadata"},
		{"memory_add", `{}`, engine.CodeInvalidArgument, "content is required"},
		{"memory_add", `{"content": null}`, engine.CodeInvalidArgument, "content is required"},
		{"memory_search", `{"limit": "ten"}`, engine.CodeInvalidArgument, `field "limit" must be integer, but a JSON string was given`},
		{"memory_search", `{"since": "yesterday"}`, engine.CodeInvalidArgument, "RFC 3339"},
		{"memory_search", `{"entity": {"nme": "x"}}`, engine.CodeInvalidArgument, `unknown field "nme"`},
		{"memory_search", `{"mode": "fuzzy"}`, engine.CodeInvalidArgument, "use hybrid, vector, text or recent"},
		{"memory_search", `["query"]`, engine.CodeInvalidArgument, "must be a JSON object"},
		{"memory_search", `{"query": `, engine.CodeInvalidArgument, "not valid JSON"},
		{"memory_search", `{"namespace": "Has Spaces"}`, engine.CodeInvalidArgument, "is not valid"},
		{"namespace_list", `{"x": 1}`, engine.CodeInvalidArgument, "takes no arguments"},
		{"state_get", `{"key": "nope"}`, engine.CodeNotFound, "default/nope"},
		{"memory_get", `{"id": "mem_nope"}`, engine.CodeNotFound, "does not exist"},
	} {
		e := callErr(t, s, tc.op, tc.args)
		if e.Code != tc.code || !strings.Contains(e.Message, tc.contains) {
			t.Errorf("%s %s:\n  got  %s: %s\n  want %s: ...%s...", tc.op, tc.args, e.Code, e.Message, tc.code, tc.contains)
		}
	}
	// Nothing above created anything.
	if list := call(t, s, ctx, "namespace_list", `{}`); len(list["namespaces"].([]any)) != 0 {
		t.Fatalf("failed calls created namespaces: %v", list)
	}
}

type denyWrites struct{}

func (denyWrites) Authorize(_ context.Context, p Principal, a Action) error {
	if !a.ReadOnly && p.ID != "key:admin" {
		return errors.New("this key is read-only")
	}
	return nil
}

type recorder struct{ calls []Call }

func (r *recorder) RecordUsage(_ context.Context, c Call) { r.calls = append(r.calls, c) }
func (r *recorder) RecordAudit(_ context.Context, c Call) { r.calls = append(r.calls, c) }

// The extension points an enterprise build relies on: who is calling, what
// they may do, and a record of what they did.
func TestPolicyHooks(t *testing.T) {
	meter, audit := &recorder{}, &recorder{}
	s := newService(t, Options{Authorizer: denyWrites{}, Meters: []Meter{meter}, Audit: audit})

	admin := WithPrincipal(ctx, Principal{ID: "key:admin"})
	call(t, s, admin, "memory_add", `{"content": "written by the admin key", "namespace": "team"}`)

	// The anonymous principal may read but not write.
	call(t, s, ctx, "memory_search", `{"namespace": "team"}`)
	_, err := s.Call(ctx, "memory_add", json.RawMessage(`{"content": "x", "namespace": "team"}`))
	if engine.CodeOf(err) != engine.CodePermissionDenied || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("denied write: %v", err)
	}

	// Every call was metered and audited, with its outcome.
	for name, rec := range map[string]*recorder{"meter": meter, "audit": audit} {
		if len(rec.calls) != 3 {
			t.Fatalf("%s saw %d calls, want 3", name, len(rec.calls))
		}
		first, last := rec.calls[0], rec.calls[2]
		if first.Operation != "memory_add" || first.Namespace != "team" || first.Principal.ID != "key:admin" || first.Code != "" || first.ReadOnly || first.RequestBytes == 0 {
			t.Errorf("%s: first call = %+v", name, first)
		}
		if last.Code != engine.CodePermissionDenied || last.Principal.ID != "anonymous" {
			t.Errorf("%s: denied call = %+v", name, last)
		}
		if !rec.calls[1].ReadOnly {
			t.Errorf("%s: search not marked read-only", name)
		}
	}

	// The principal is the actor on every record it wrote.
	logPage := call(t, s, admin, "log_read", `{"namespace": "team"}`)
	for _, rec := range logPage["records"].([]any) {
		if rec.(map[string]any)["actor"] != "key:admin" {
			t.Fatalf("log record without the writing principal: %v", rec)
		}
	}
}

func TestOpenAPI(t *testing.T) {
	s := newService(t, Options{})
	b, err := json.Marshal(OpenAPI(s, "test"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		OpenAPI string
		Paths   map[string]map[string]struct {
			OperationID string
			RequestBody struct {
				Content map[string]struct{ Schema map[string]any }
			}
		}
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.OpenAPI != "3.1.0" || len(doc.Paths) != len(s.Operations()) {
		t.Fatalf("openapi %q with %d paths, want %d", doc.OpenAPI, len(doc.Paths), len(s.Operations()))
	}
	post := doc.Paths["/v1/memory_add"]["post"]
	if post.OperationID != "memory_add" || post.RequestBody.Content["application/json"].Schema["type"] != "object" {
		t.Fatalf("memory_add path: %+v", post)
	}
}

// docs/api.md is generated. This test fails when it is stale, and rewrites
// it when run with HOLDFAST_UPDATE_DOCS=1 (which is what `make docs` does).
func TestReferenceIsUpToDate(t *testing.T) {
	const path = "../docs/api.md"
	want := Markdown(newService(t, Options{}))
	if os.Getenv("HOLDFAST_UPDATE_DOCS") != "" {
		if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run `make docs` to generate it)", err)
	}
	if string(got) != want {
		t.Fatalf("%s is out of date with the operation registry; run `make docs`", path)
	}
}

// encoding/json names the field of a type error differently across Go
// versions: 1.24.0 prefixes the Go type ("MemoryQuery.limit"), later ones do
// not. The message must be the same on every Go version go.mod allows.
func TestTypeErrorNamesTheJSONField(t *testing.T) {
	schema := SchemaOf(reflect.TypeOf(engine.MemoryQuery{}), true)
	for _, tc := range []struct{ field, structName, want string }{
		{"limit", "MemoryQuery", `field "limit" must be integer, but a JSON string was given`},
		{"MemoryQuery.limit", "MemoryQuery", `field "limit" must be integer, but a JSON string was given`},
		{"entity.type", "EntityRef", `field "entity.type" must be a different type`},
		{"MemoryQuery.EntityRef.entity.type", "EntityRef", `field "entity.type" must be a different type`},
	} {
		err := &json.UnmarshalTypeError{Value: "string", Type: reflect.TypeOf(0), Field: tc.field, Struct: tc.structName}
		if e := describeDecodeError(err, schema); !strings.Contains(e.Message, tc.want) {
			t.Errorf("Field %q: got %q, want it to contain %q", tc.field, e.Message, tc.want)
		}
	}
}
