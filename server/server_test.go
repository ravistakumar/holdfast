package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ravistakumar/holdfast/api"
	"github.com/ravistakumar/holdfast/embed"
	"github.com/ravistakumar/holdfast/engine"
	"github.com/ravistakumar/holdfast/mcp"
)

// newServer builds the whole stack the way `holdfast serve` does, on a
// temporary data directory. Tests drive it through ServeHTTP, so no socket is
// opened.
func newServer(t *testing.T, configure func(*Options)) *Server {
	t.Helper()
	eng, err := engine.Open(engine.Options{Dir: t.TempDir(), Embedder: embed.NewHash(64), Sync: engine.SyncNever})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	metrics := NewMetrics("test")
	svc := api.New(eng, api.Options{Meters: []api.Meter{metrics}})
	mcpServer, err := mcp.New(mcp.Options{Service: svc, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	opts := Options{Service: svc, MCP: mcpServer, Metrics: metrics, Version: "test"}
	if configure != nil {
		configure(&opts)
	}
	return New(opts)
}

type response struct {
	*httptest.ResponseRecorder
	t *testing.T
}

// json decodes the body as a JSON object.
func (r response) json() map[string]any {
	r.t.Helper()
	if ct := r.Header().Get("Content-Type"); ct != "application/json" {
		r.t.Fatalf("Content-Type is %q, want application/json; body: %s", ct, r.Body)
	}
	var v map[string]any
	if err := json.Unmarshal(r.Body.Bytes(), &v); err != nil {
		r.t.Fatalf("body is not a JSON object: %s", r.Body)
	}
	return v
}

// errorCode returns the code of an error envelope.
func (r response) errorCode() string {
	r.t.Helper()
	e, ok := r.json()["error"].(map[string]any)
	if !ok {
		r.t.Fatalf("not an error envelope: %s", r.Body)
	}
	if e["message"] == "" {
		r.t.Fatalf("error without a message: %s", r.Body)
	}
	return e["code"].(string)
}

func do(t *testing.T, s *Server, method, target, body string, headers ...string) response {
	t.Helper()
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return response{rec, t}
}

func TestOperationRoundTrip(t *testing.T) {
	s := newServer(t, nil)

	// A bare `curl -d` sends a form content type; the body is JSON regardless.
	res := do(t, s, "POST", "/v1/memory_add", `{"content":"The deploy window is Tuesday 14:00 UTC","kind":"fact"}`,
		"Content-Type", "application/x-www-form-urlencoded")
	if res.Code != 200 {
		t.Fatalf("memory_add: %d %s", res.Code, res.Body)
	}
	mem := res.json()["memory"].(map[string]any)
	if !strings.HasPrefix(mem["id"].(string), "mem_") || mem["kind"] != "fact" {
		t.Fatalf("memory: %v", mem)
	}
	if res.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Error("responses should forbid content sniffing")
	}

	res = do(t, s, "POST", "/v1/memory_search", `{"query":"when can we deploy?"}`, "Content-Type", "application/json")
	hits := res.json()["memories"].([]any)
	if res.Code != 200 || len(hits) != 1 || hits[0].(map[string]any)["id"] != mem["id"] {
		t.Fatalf("memory_search: %d %s", res.Code, res.Body)
	}

	// An empty body means "no arguments".
	if res := do(t, s, "POST", "/v1/namespace_list", ""); res.Code != 200 || res.json()["default"] != "default" {
		t.Fatalf("namespace_list: %d %s", res.Code, res.Body)
	}

	// ?namespace sets the namespace for a request that names none; the body wins.
	do(t, s, "POST", "/v1/memory_add?namespace=project-x", `{"content":"only in project-x"}`)
	count := func(target, body string) int {
		t.Helper()
		res := do(t, s, "POST", target, body)
		if res.Code != 200 {
			t.Fatalf("%s: %d %s", target, res.Code, res.Body)
		}
		return len(res.json()["memories"].([]any))
	}
	if n := count("/v1/memory_search?namespace=project-x", `{}`); n != 1 {
		t.Errorf("project-x holds %d memories, want 1", n)
	}
	if n := count("/v1/memory_search?namespace=project-x", `{"namespace":"default"}`); n != 1 {
		t.Errorf("a namespace in the body should win over the query parameter; got %d memories", n)
	}
	if n := count("/v1/memory_search", `{"mode":"recent"}`); n != 1 {
		t.Errorf("the default namespace sees %d memories, want only its own", n)
	}
	if res := do(t, s, "POST", "/v1/memory_search?namespace=Not%20Valid", `{}`); res.Code != 400 || res.errorCode() != "invalid_argument" {
		t.Errorf("invalid namespace: %d %s", res.Code, res.Body)
	}
}

func TestErrorsAreJSONWithMatchingStatus(t *testing.T) {
	s := newServer(t, func(o *Options) { o.MaxBodyBytes = 2048 })
	do(t, s, "POST", "/v1/state_put", `{"key":"plan","value":{"step":1}}`)

	for name, tc := range map[string]struct {
		method, target, body string
		status               int
		code                 string
	}{
		"unknown operation":  {"POST", "/v1/memory_serch", `{}`, 404, "unknown_operation"},
		"unknown field":      {"POST", "/v1/memory_add", `{"text":"x"}`, 400, "invalid_argument"},
		"missing field":      {"POST", "/v1/memory_add", `{}`, 400, "invalid_argument"},
		"not JSON":           {"POST", "/v1/memory_add", `content=x`, 400, "invalid_argument"},
		"missing record":     {"POST", "/v1/state_get", `{"key":"nope"}`, 404, "not_found"},
		"lost race":          {"POST", "/v1/state_put", `{"key":"plan","value":{},"if_version":7}`, 409, "version_conflict"},
		"create over exists": {"POST", "/v1/state_put", `{"key":"plan","value":{},"if_version":0}`, 409, "version_conflict"},
		"body too large":     {"POST", "/v1/memory_add", `{"content":"` + strings.Repeat("x", 4096) + `"}`, 413, "payload_too_large"},
		"wrong method":       {"GET", "/v1/memory_search", ``, 405, "invalid_argument"},
		"unknown path":       {"GET", "/v2/anything", ``, 404, "not_found"},
		"unknown GET in v1":  {"GET", "/v1/nope", ``, 404, "not_found"},
	} {
		res := do(t, s, tc.method, tc.target, tc.body)
		if res.Code != tc.status || res.errorCode() != tc.code {
			t.Errorf("%s: HTTP %d %s; want HTTP %d with code %s", name, res.Code, res.Body, tc.status, tc.code)
		}
	}

	// Errors carry what a caller needs to recover, not just a label.
	res := do(t, s, "POST", "/v1/state_put", `{"key":"plan","value":{},"if_version":7}`)
	details := res.json()["error"].(map[string]any)["details"].(map[string]any)
	if details["current_version"] != float64(1) {
		t.Errorf("version_conflict details: %v", details)
	}
	res = do(t, s, "POST", "/v1/memory_serch", `{}`)
	if msg := res.json()["error"].(map[string]any)["message"].(string); !strings.Contains(msg, `did you mean "memory_search"`) {
		t.Errorf("unknown operation message: %q", msg)
	}
	if res := do(t, s, "GET", "/v1/memory_search", ""); res.Header().Get("Allow") != "POST" {
		t.Error("405 without an Allow header")
	}
}

func TestAuthentication(t *testing.T) {
	keys, err := ParseKeys("ci:s3cret-one, laptop:s3cret-two")
	if err != nil {
		t.Fatal(err)
	}
	s := newServer(t, func(o *Options) { o.Authenticator = keys })

	// Liveness, readiness and the index are open: probes carry no credentials.
	for _, path := range []string{"/healthz", "/readyz", "/"} {
		if res := do(t, s, "GET", path, ""); res.Code != 200 {
			t.Errorf("GET %s without a key: %d", path, res.Code)
		}
	}
	// Everything else needs a key.
	for _, req := range [][2]string{
		{"POST", "/v1/memory_search"}, {"GET", "/v1/operations"}, {"GET", "/v1/openapi.json"}, {"GET", "/metrics"}, {"POST", "/mcp"},
	} {
		res := do(t, s, req[0], req[1], `{}`)
		if res.Code != 401 || res.errorCode() != "unauthenticated" || !strings.HasPrefix(res.Header().Get("WWW-Authenticate"), "Bearer") {
			t.Errorf("%s %s without a key: %d %s", req[0], req[1], res.Code, res.Body)
		}
	}
	for _, header := range []string{"Bearer wrong-key-000", "Bearer ", "Basic s3cret-one", "s3cret-one"} {
		if res := do(t, s, "POST", "/v1/memory_search", `{}`, "Authorization", header); res.Code != 401 {
			t.Errorf("Authorization %q: %d", header, res.Code)
		}
	}

	if res := do(t, s, "POST", "/v1/memory_add", `{"content":"written by CI"}`, "Authorization", "Bearer s3cret-one"); res.Code != 200 {
		t.Fatalf("valid key: %d %s", res.Code, res.Body)
	}
	if res := do(t, s, "POST", "/v1/memory_add", `{"content":"written from the laptop"}`, "Authorization", "bearer s3cret-two"); res.Code != 200 {
		t.Fatalf("second key, lower-case scheme: %d %s", res.Code, res.Body)
	}
	// The key's name, never its secret, is recorded as the author of each change.
	res := do(t, s, "POST", "/v1/log_read", `{}`, "Authorization", "Bearer s3cret-one")
	var actors []string
	for _, rec := range res.json()["records"].([]any) {
		if a, ok := rec.(map[string]any)["actor"].(string); ok {
			actors = append(actors, a)
		}
	}
	if got := strings.Join(actors, ","); !strings.Contains(got, "key:ci") || !strings.Contains(got, "key:laptop") || strings.Contains(res.Body.String(), "s3cret") {
		t.Errorf("actors in the log: %q", got)
	}
	if res := do(t, s, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, "Authorization", "Bearer s3cret-one"); res.Code != 200 {
		t.Errorf("/mcp with a key: %d %s", res.Code, res.Body)
	}
}

func TestParseKeys(t *testing.T) {
	for _, spec := range []string{"", " ", ",", " , "} {
		keys, err := ParseKeys(spec)
		if err != nil || keys != nil {
			t.Errorf("ParseKeys(%q) = %v, %v; want a nil Authenticator, which means no authentication", spec, keys, err)
		}
	}
	// A name is logged and recorded as the author of writes, so it must look
	// like one: a key with a colon in it is refused, not split, which would
	// put the part before the colon in the logs and check only the rest.
	for _, spec := range []string{"short", "name:short", ":s3cret-one", "good-enough-key,bad",
		"Zm9v+YmFy/:c2VjcmV0LXRhaWw=", "a b:s3cret-one"} {
		if _, err := ParseKeys(spec); err == nil {
			t.Errorf("ParseKeys(%q) should fail", spec)
		}
	}
	keys, err := ParseKeys("just-a-secret")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/memory_search", nil)
	req.Header.Set("Authorization", "Bearer just-a-secret")
	if p, err := keys.Authenticate(req); err != nil || p.ID != "key:default" {
		t.Errorf("an unnamed key: %v, %v", p, err)
	}
}

// A page open in the user's browser must not be able to drive a local server.
func TestRequestsFromWebPages(t *testing.T) {
	s := newServer(t, func(o *Options) { o.AllowedOrigins = []string{"http://localhost:6274/", " https://app.example.com "} })

	for _, origin := range []string{"https://evil.example", "http://localhost:9999", "null"} {
		for _, req := range [][2]string{{"POST", "/v1/memory_add"}, {"POST", "/mcp"}, {"GET", "/v1/operations"}, {"OPTIONS", "/v1/memory_add"}} {
			res := do(t, s, req[0], req[1], `{"content":"planted by a web page"}`, "Origin", origin)
			if res.Code != 403 || res.errorCode() != "permission_denied" || res.Header().Get("Access-Control-Allow-Origin") != "" {
				t.Errorf("%s %s from %s: %d %s", req[0], req[1], origin, res.Code, res.Body)
			}
		}
	}
	if res := do(t, s, "POST", "/v1/memory_search", `{}`); len(res.json()["memories"].([]any)) != 0 {
		t.Fatal("a refused request was carried out")
	}

	// Allowed origins get through, with the headers a browser needs.
	res := do(t, s, "POST", "/v1/memory_add", `{"content":"from the allowed app"}`, "Origin", "http://localhost:6274")
	if res.Code != 200 || res.Header().Get("Access-Control-Allow-Origin") != "http://localhost:6274" || res.Header().Get("Vary") != "Origin" {
		t.Errorf("allowed origin: %d %v", res.Code, res.Header())
	}
	res = do(t, s, "OPTIONS", "/v1/memory_add", "", "Origin", "https://app.example.com", "Access-Control-Request-Method", "POST")
	if res.Code != 204 || !strings.Contains(res.Header().Get("Access-Control-Allow-Methods"), "POST") ||
		!strings.Contains(res.Header().Get("Access-Control-Allow-Headers"), "Authorization") {
		t.Errorf("preflight: %d %v", res.Code, res.Header())
	}
	// Programs that are not browsers send no Origin and are unaffected.
	if res := do(t, s, "POST", "/v1/memory_search", `{}`); res.Code != 200 {
		t.Errorf("no Origin: %d", res.Code)
	}
}

func TestDiscoveryAndOperations(t *testing.T) {
	s := newServer(t, nil)

	index := do(t, s, "GET", "/", "").json()
	if index["name"] != "holdfast" || index["operations"] != "/v1/operations" || index["mcp"] != "/mcp" {
		t.Errorf("index: %v", index)
	}

	listing := do(t, s, "GET", "/v1/operations", "").json()
	ops := listing["operations"].([]any)
	if len(ops) != len(s.opts.Service.Operations()) || listing["default_namespace"] != "default" {
		t.Fatalf("operations listing: %d operations", len(ops))
	}
	first := ops[0].(map[string]any)
	in := first["input_schema"].(map[string]any)
	if first["name"] != "context_get" || first["read_only"] != true || in["type"] != "object" || in["additionalProperties"] != false ||
		first["output_schema"].(map[string]any)["type"] != "object" {
		t.Errorf("first operation: %v", first)
	}

	doc := do(t, s, "GET", "/v1/openapi.json", "").json()
	if doc["openapi"] != "3.1.0" || doc["paths"].(map[string]any)["/v1/memory_search"] == nil {
		t.Errorf("OpenAPI document: %v", doc["openapi"])
	}

	// Metrics count what happened, by operation and outcome.
	do(t, s, "POST", "/v1/memory_add", `{"content":"one"}`)
	do(t, s, "POST", "/v1/memory_add", `{}`)
	do(t, s, "POST", "/v1/made_up_by_a_caller", `{}`)
	res := do(t, s, "GET", "/metrics", "")
	text := res.Body.String()
	for _, want := range []string{
		`holdfast_build_info{version="test"} 1`,
		`holdfast_namespaces 1`,
		`holdfast_operations_total{operation="memory_add",code="ok"} 1`,
		`holdfast_operations_total{operation="memory_add",code="invalid_argument"} 1`,
		`holdfast_operations_total{operation="unknown",code="unknown_operation"} 1`,
		`holdfast_operation_duration_seconds_bucket{operation="memory_add",le="+Inf"} 2`,
		`holdfast_operation_duration_seconds_count{operation="memory_add"} 2`,
		"# TYPE holdfast_operation_duration_seconds histogram",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("metrics lack %q", want)
		}
	}
	if res.Code != 200 || !strings.HasPrefix(res.Header().Get("Content-Type"), "text/plain") || strings.Contains(text, "made_up_by_a_caller") {
		t.Errorf("metrics response: %d %q", res.Code, res.Header().Get("Content-Type"))
	}

	// The MCP endpoint is the same service behind another protocol.
	res = do(t, s, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_search","arguments":{}}}`)
	if res.Code != 200 || !strings.Contains(res.Body.String(), "mem_") {
		t.Errorf("/mcp: %d %s", res.Code, res.Body)
	}
}

func TestOptionalEndpointsAndMiddleware(t *testing.T) {
	var seen []string
	tag := func(name string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = append(seen, name)
				next.ServeHTTP(w, r)
			})
		}
	}
	s := newServer(t, func(o *Options) {
		o.MCP, o.Metrics = nil, nil
		o.Middleware = []func(http.Handler) http.Handler{tag("outer"), tag("inner")}
	})
	for _, path := range []string{"/mcp", "/metrics"} {
		if res := do(t, s, "GET", path, ""); res.Code != 404 || res.errorCode() != "not_found" {
			t.Errorf("GET %s when disabled: %d", path, res.Code)
		}
	}
	seen = nil
	if res := do(t, s, "GET", "/healthz", ""); res.Code != 200 || res.json()["status"] != "ok" {
		t.Errorf("healthz: %d", res.Code)
	}
	if strings.Join(seen, ",") != "outer,inner" {
		t.Errorf("middleware ran as %v, want outer then inner", seen)
	}
}
