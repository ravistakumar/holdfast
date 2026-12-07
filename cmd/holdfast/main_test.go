package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ravistakumar/holdfast/api"
)

// result is what one command left behind.
type result struct {
	code   int
	stdout string
	stderr string
}

// json decodes stdout as a JSON object.
func (r result) json(t *testing.T) map[string]any {
	t.Helper()
	var v map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &v); err != nil {
		t.Fatalf("stdout is not a JSON object: %q (stderr: %q)", r.stdout, r.stderr)
	}
	return v
}

// harness runs commands in memory with a controlled environment.
type harness struct {
	t     *testing.T
	env   map[string]string
	stdin string
	http  *http.Client
}

func (h *harness) run(args ...string) result {
	h.t.Helper()
	var stdout, stderr bytes.Buffer
	c := &cli{
		env:    func(name string) string { return h.env[name] },
		stdin:  strings.NewReader(h.stdin),
		stdout: &stdout,
		stderr: &stderr,
		http:   h.http,
	}
	code := c.run(args)
	return result{code, stdout.String(), stderr.String()}
}

// ok runs a command that must succeed.
func (h *harness) ok(args ...string) result {
	h.t.Helper()
	r := h.run(args...)
	if r.code != exitOK {
		h.t.Fatalf("holdfast %s: exit %d\nstdout: %s\nstderr: %s", strings.Join(args, " "), r.code, r.stdout, r.stderr)
	}
	return r
}

func newHarness(t *testing.T) *harness {
	return &harness{t: t, env: map[string]string{"HOLDFAST_FSYNC": "never"}}
}

// handlerTransport answers HTTP requests from a handler, so that commands
// that call a server can be tested without opening a socket.
type handlerTransport struct{ handler http.Handler }

func (h handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, r)
	return rec.Result(), nil
}

// withServer builds a server the way `holdfast serve` does and points the
// harness's HTTP client at it.
func (h *harness) withServer(dir string, cfg func(*serveConfig)) *app {
	h.t.Helper()
	c := &cli{env: func(name string) string { return h.env[name] }, stdout: io.Discard, stderr: io.Discard}
	sc := serveConfig{mcpTools: "core"}
	sc.settings = c.envSettings(dir)
	if cfg != nil {
		cfg(&sc)
	}
	a, err := c.build(sc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		h.t.Fatalf("build: %v", err)
	}
	h.t.Cleanup(func() { a.eng.Close() })
	h.http = &http.Client{Transport: handlerTransport{a.handler}}
	return a
}

func TestOperationCommandsOnADataDirectory(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()

	added := h.ok("memory_add", "--data", dir, "--content", "Ada prefers Go; use <generics> & errors.Is",
		"--kind", "preference", "--entities", `{"type":"person","name":"Ada"}`, "--metadata", `{"project":"atlas"}`).json(t)
	mem := added["memory"].(map[string]any)
	if !strings.HasPrefix(mem["id"].(string), "mem_") || len(mem["entities"].([]any)) != 1 {
		t.Fatalf("memory_add: %v", added)
	}

	found := h.ok("memory_search", "--data", dir, "--query", "which language does Ada like?", "--limit=1")
	if hits := found.json(t)["memories"].([]any); len(hits) != 1 || hits[0].(map[string]any)["id"] != mem["id"] {
		t.Fatalf("memory_search: %s", found.stdout)
	}
	// Output is for reading: indented, and with text as it was written.
	if !strings.Contains(found.stdout, "use <generics> & errors.Is") || !strings.Contains(found.stdout, "\n  \"memories\": [") {
		t.Errorf("memory_search output: %s", found.stdout)
	}

	// State: any JSON as the value, compare-and-swap, merge.
	h.ok("state_put", "--data", dir, "--key", "plan", "--value", `{"step":1,"todo":["a"]}`, "--if-version", "0")
	merged := h.ok("state_put", "--data", dir, "--key", "plan", "--value", `{"step":2}`, "--merge", "--if_version=1").json(t)
	doc := merged["document"].(map[string]any)
	if v := doc["value"].(map[string]any); doc["version"] != float64(2) || v["step"] != float64(2) || v["todo"] == nil {
		t.Fatalf("merged document: %v", doc)
	}
	h.ok("state_put", "--data", dir, "--key", "note", "--value", "plain text is a string")
	if got := h.ok("state_get", "--data", dir, "--key", "note").json(t)["document"].(map[string]any)["value"]; got != "plain text is a string" {
		t.Errorf("a value that is not JSON should be stored as a string; got %v", got)
	}

	// A failed operation exits 1 with the API's error on stderr and nothing on stdout.
	lost := h.run("state_put", "--data", dir, "--key", "plan", "--value", "3", "--if-version", "1")
	var envelope struct {
		Error struct {
			Code    string         `json:"code"`
			Details map[string]any `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(lost.stderr), &envelope); err != nil || lost.code != exitFailed || lost.stdout != "" ||
		envelope.Error.Code != "version_conflict" || envelope.Error.Details["current_version"] != float64(2) {
		t.Fatalf("a lost race: exit %d, stdout %q, stderr %q", lost.code, lost.stdout, lost.stderr)
	}

	// Arrays from repeated flags; hyphens for underscores.
	h.ok("event_append", "--data", dir, "--type", "tool_call", "--tool", "search", "--duration-ms", "120", "--session", "s1", "--payload", `{"q":"go"}`)
	h.ok("event_append", "--data", dir, "--type", "message", "--session", "s1")
	h.ok("event_append", "--data", dir, "--type", "error", "--session", "s1")
	events := h.ok("event_list", "--data", dir, "--types", "tool_call", "--types", "message", "--order", "asc").json(t)["events"].([]any)
	if len(events) != 2 || events[0].(map[string]any)["duration_ms"] != float64(120) {
		t.Fatalf("event_list: %v", events)
	}

	// The environment picks the namespace; a flag overrides it.
	h.env["HOLDFAST_NAMESPACE"] = "project-x"
	h.ok("memory_add", "--data", dir, "--content", "only in project-x")
	if n := h.ok("namespace_stats", "--data", dir).json(t); n["name"] != "project-x" || n["memories"] != float64(1) {
		t.Errorf("namespace from the environment: %v", n)
	}
	if n := h.ok("namespace_stats", "--data", dir, "--namespace", "default").json(t); n["memories"] != float64(1) || n["events"] != float64(3) {
		t.Errorf("namespace from a flag: %v", n)
	}
	delete(h.env, "HOLDFAST_NAMESPACE")

	// A directory that is already open cannot be opened again; the error says so.
	h.withServer(dir, nil)
	busy := h.run("namespace_list", "--data", dir)
	if busy.code != exitFailed || !strings.Contains(busy.stderr, "in use by another Holdfast process") {
		t.Errorf("opening a directory twice: exit %d, %s", busy.code, busy.stderr)
	}
}

func TestOperationCommandsAgainstAServer(t *testing.T) {
	h := newHarness(t)
	h.env["HOLDFAST_API_KEYS"] = "ci:s3cret-one"
	h.withServer(t.TempDir(), nil)

	denied := h.run("memory_add", "--content", "x")
	if denied.code != exitFailed || !strings.Contains(denied.stderr, `"code": "unauthenticated"`) {
		t.Fatalf("no key: exit %d, %s", denied.code, denied.stderr)
	}
	h.env["HOLDFAST_API_KEY"] = "s3cret-one"
	added := h.ok("memory_add", "--content", "The deploy window is Tuesday <14:00 UTC>", "--url", "http://holdfast.test")
	if !strings.Contains(added.stdout, `"content": "The deploy window is Tuesday <14:00 UTC>"`) {
		t.Errorf("memory_add: %s", added.stdout)
	}
	if hits := h.ok("memory_search", "--query", "when can we deploy?").json(t)["memories"].([]any); len(hits) != 1 {
		t.Errorf("memory_search: %v", hits)
	}
	// A key on the command line is visible to every user of the machine (ps),
	// so there is no flag for it: the error says where the key goes instead.
	if r := h.run("memory_search", "--api-key", "wrong-key-000"); r.code != exitUsage ||
		!strings.Contains(r.stderr, "HOLDFAST_API_KEY") || strings.Contains(r.stderr, "wrong-key-000") {
		t.Errorf("--api-key: exit %d, stderr %q", r.code, r.stderr)
	}
	h.env["HOLDFAST_API_KEY"] = "wrong-key-000"
	if r := h.run("memory_search"); r.code != exitFailed {
		t.Errorf("a wrong HOLDFAST_API_KEY should fail; exit %d", r.code)
	}
	h.env["HOLDFAST_API_KEY"] = "s3cret-one"
	// The whole arguments object can come from --json or standard input; flags win.
	h.stdin = `{"query":"deploy","limit":50,"mode":"text"}`
	got := h.ok("memory_search", "--json", "-", "--limit", "1").json(t)
	if got["mode"] != "text" || len(got["memories"].([]any)) != 1 {
		t.Errorf("--json -: %v", got)
	}
	if r := h.run("memory_search", "--data", t.TempDir(), "--url", "http://holdfast.test"); r.code != exitUsage {
		t.Errorf("--url with --data should be refused; exit %d", r.code)
	}
	// An unreachable or wrong server is reported as an error, in the same shape.
	h.http = &http.Client{Transport: handlerTransport{http.NotFoundHandler()}}
	if r := h.run("memory_search"); r.code != exitFailed || !strings.Contains(r.stderr, `"code": "internal"`) || !strings.Contains(r.stderr, "404") {
		t.Errorf("not a Holdfast server: exit %d, %s", r.code, r.stderr)
	}
}

func TestOperationFlagParsing(t *testing.T) {
	registry := api.New(nil, api.Options{})
	parse := func(stdin, op string, args ...string) (string, error) {
		t.Helper()
		c := &cli{env: func(string) string { return "" }, stdin: strings.NewReader(stdin), stdout: io.Discard, stderr: io.Discard}
		inv, err := c.parseOperation(registry.Lookup(op), args)
		if err != nil {
			return "", err
		}
		return string(inv.args), nil
	}
	for _, tc := range []struct {
		name  string
		stdin string
		op    string
		args  []string
		want  string
	}{
		{"no flags", "", "memory_search", nil, `{}`},
		{"string taken as written", "", "memory_add", []string{"--content", `{"not":"parsed"} 42`}, `{"content":"{\"not\":\"parsed\"} 42"}`},
		{"a value may look like a flag", "", "memory_add", []string{"--content", "--verbose is a flag"}, `{"content":"--verbose is a flag"}`},
		{"equals form", "", "memory_add", []string{"--content=a=b"}, `{"content":"a=b"}`},
		{"numbers", "", "memory_search", []string{"--limit", "07", "--min-similarity", "0.25"}, `{"limit":7,"min_similarity":0.25}`},
		{"field order follows the schema", "", "memory_search", []string{"--limit", "3", "--query", "q"}, `{"query":"q","limit":3}`},
		{"boolean alone", "", "state_put", []string{"--key", "k", "--value", "1", "--merge"}, `{"key":"k","value":1,"merge":true}`},
		{"boolean with a value", "", "state_put", []string{"--merge", "false", "--key", "k", "--value", "x"}, `{"key":"k","value":"x","merge":false}`},
		{"boolean with equals", "", "state_put", []string{"--merge=false", "--key=k", "--value=null"}, `{"key":"k","value":null,"merge":false}`},
		{"any JSON: object", "", "state_put", []string{"--key", "k", "--value", ` {"a": [1, 2]} `}, `{"key":"k","value":{"a": [1, 2]}}`},
		{"any JSON: quoted string", "", "state_put", []string{"--key", "k", "--value", `"42"`}, `{"key":"k","value":"42"}`},
		{"any JSON: text", "", "state_put", []string{"--key", "k", "--value", "half {done"}, `{"key":"k","value":"half {done"}`},
		{"repeated array flag", "", "event_list", []string{"--types", "a", "--types", "b,c"}, `{"types":["a","b,c"]}`},
		{"whole array as JSON", "", "event_list", []string{"--types", `["a", "b"]`}, `{"types":["a","b"]}`},
		{"array of objects", "", "memory_add", []string{"--content", "x", "--entities", `{"type":"person","name":"Ada"}`, "--entities", `{"id":"ent_1"}`},
			`{"content":"x","entities":[{"type":"person","name":"Ada"},{"id":"ent_1"}]}`},
		{"array of numbers", "", "memory_search", []string{"--vector", "0.5", "--vector", "-1"}, `{"vector":[0.5,-1]}`},
		{"object", "", "memory_search", []string{"--filter", `{"project":"atlas"}`}, `{"filter":{"project":"atlas"}}`},
		{"hyphens and underscores", "", "state_delete", []string{"--key", "k", "--if-version", "3"}, `{"key":"k","if_version":3}`},
		{"unsigned beyond int64", "", "state_delete", []string{"--key", "k", "--if_version", "18446744073709551615"}, `{"key":"k","if_version":18446744073709551615}`},
		{"--json alone", "", "memory_search", []string{"--json", `{"query":"q","limit":2}`}, `{"query":"q","limit":2}`},
		{"flags override --json", "", "memory_search", []string{"--json", `{"query":"q","limit":2}`, "--limit", "9"}, `{"query":"q","limit":9}`},
		{"--json from stdin", `{"query":"from stdin"}`, "memory_search", []string{"--json", "-"}, `{"query":"from stdin"}`},
		{"unknown fields in --json reach the server", "", "memory_search", []string{"--json", `{"zzz":1,"query":"q"}`}, `{"query":"q","zzz":1}`},
	} {
		got, err := parse(tc.stdin, tc.op, tc.args...)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %s, %v; want %s", tc.name, got, err, tc.want)
		}
	}

	for name, tc := range map[string]struct {
		op   string
		args []string
		want string
	}{
		"unknown flag":        {"memory_search", []string{"--qery", "x"}, `did you mean "query"`},
		"missing value":       {"memory_search", []string{"--query"}, "--query needs a value"},
		"stray argument":      {"memory_add", []string{"--content", "two", "words"}, `unexpected argument "words"`},
		"single dash":         {"memory_search", []string{"-query", "x"}, "unexpected argument"},
		"not an integer":      {"memory_search", []string{"--limit", "ten"}, "needs a whole number"},
		"not a number":        {"memory_search", []string{"--min-similarity", "high"}, "needs a number"},
		"not a boolean":       {"state_put", []string{"--merge=maybe"}, "is a boolean"},
		"not an object":       {"memory_search", []string{"--filter", "project=atlas"}, "needs a JSON object"},
		"entity needs fields": {"memory_search", []string{"--entity", "Ada"}, "with fields id, type, name"},
		"broken array":        {"event_list", []string{"--types", `["a",`}, "not valid JSON"},
		"array item type":     {"memory_search", []string{"--vector", "x"}, "needs a number"},
		"--json not object":   {"memory_search", []string{"--json", "[1]"}, "--json must be a JSON object"},
	} {
		_, err := parse("", tc.op, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %v, want one containing %q", name, err, tc.want)
		}
	}
}

// The flags that address a call must never shadow a field of an operation.
func TestReservedFlagsDoNotShadowFields(t *testing.T) {
	for _, op := range api.New(nil, api.Options{}).Operations() {
		for _, name := range reserved {
			if op.Input.Property(name) != nil {
				t.Errorf("operation %s has a field %q, which the command line reserves", op.Name, name)
			}
		}
	}
}

func TestHelpAndListings(t *testing.T) {
	h := newHarness(t)
	registry := api.New(nil, api.Options{})

	if r := h.run(); r.code != exitUsage || !strings.Contains(r.stderr, "Usage:") {
		t.Errorf("no arguments: exit %d", r.code)
	}
	for _, args := range [][]string{{"help"}, {"--help"}, {"-h"}} {
		if r := h.ok(args...); !strings.Contains(r.stdout, "holdfast serve") || r.stderr != "" {
			t.Errorf("%v: %q", args, r.stdout)
		}
	}
	if r := h.ok("version"); !strings.HasPrefix(r.stdout, "holdfast ") {
		t.Errorf("version: %q", r.stdout)
	}

	// Every operation is a command whose help lists each of its fields.
	listing := h.ok("ops").stdout
	for _, op := range registry.Operations() {
		if !strings.Contains(listing, op.Name) {
			t.Errorf("ops does not list %s", op.Name)
		}
		for _, args := range [][]string{{op.Name, "--help"}, {"help", op.Name}, {strings.ReplaceAll(op.Name, "_", "-"), "-h"}} {
			help := h.ok(args...).stdout
			if !strings.Contains(help, op.Summary[:20]) {
				t.Errorf("%v does not show the summary", args)
			}
			for _, p := range op.Input.Properties {
				if !strings.Contains(help, "  "+flagOf(p.Name)) {
					t.Errorf("%v does not list %s", args, flagOf(p.Name))
				}
			}
		}
	}
	if help := h.ok("memory_add", "--help").stdout; !strings.Contains(help, "--content <string>  (required)") ||
		!strings.Contains(strings.Join(strings.Fields(help), " "), "Each item is a JSON object with fields id, type, name.") {
		t.Errorf("memory_add help:\n%s", help)
	}
	if help := h.ok("memory_search", "--help").stdout; !strings.Contains(help, "--limit <integer>  (default 10)") || !strings.Contains(help, "hybrid | vector | text | recent") {
		t.Errorf("memory_search help:\n%s", help)
	}

	// The machine-readable listings.
	var described struct {
		Operations []struct {
			Name        string         `json:"name"`
			InputSchema map[string]any `json:"input_schema"`
		} `json:"operations"`
	}
	if err := json.Unmarshal([]byte(h.ok("ops", "--json").stdout), &described); err != nil ||
		len(described.Operations) != len(registry.Operations()) || described.Operations[0].InputSchema["type"] != "object" {
		t.Errorf("ops --json: %v, %d operations", err, len(described.Operations))
	}
	if md := h.ok("ops", "--markdown").stdout; md != api.Markdown(registry) {
		t.Error("ops --markdown differs from the generated reference")
	}
	for _, lang := range api.SDKLanguages {
		want, err := api.SDK(registry, lang)
		if got := h.ok("ops", "--sdk", lang).stdout; err != nil || got != want {
			t.Errorf("ops --sdk %s differs from the generated SDK (%v)", lang, err)
		}
	}
	for _, cmd := range []string{"serve", "mcp", "ops", "healthcheck"} {
		if r := h.ok(cmd, "--help"); !strings.Contains(r.stdout, "Usage") || r.stderr != "" {
			t.Errorf("%s --help: %q", cmd, r.stdout)
		}
	}
	if help := h.ok("serve", "--help").stdout; !strings.Contains(help, "HOLDFAST_API_KEYS") || !strings.Contains(help, "-embedder") || !strings.Contains(help, "$HOLDFAST_ADDR") {
		t.Errorf("serve --help:\n%s", help)
	}

	// Mistakes are answered with a pointer to what was meant.
	if r := h.run("memory_serch", "--query", "x"); r.code != exitUsage || !strings.Contains(r.stderr, `did you mean "memory_search"`) {
		t.Errorf("unknown command: exit %d, %s", r.code, r.stderr)
	}
	if r := h.run("serve", "--no-such-flag"); r.code != exitUsage || !strings.Contains(r.stderr, "no-such-flag") {
		t.Errorf("serve with an unknown flag: exit %d, %s", r.code, r.stderr)
	}
}

func TestServerAssembly(t *testing.T) {
	h := newHarness(t)
	get := func(path string, headers ...string) *http.Response {
		t.Helper()
		req := httptest.NewRequest("GET", "http://holdfast.test"+path, nil)
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		resp, err := h.http.Transport.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	// Defaults: open, hash embedder, every endpoint mounted.
	a := h.withServer(t.TempDir(), nil)
	if a.secured || a.embedder != "hash-v1:256" {
		t.Errorf("default app: secured=%v embedder=%s", a.secured, a.embedder)
	}
	for _, path := range []string{"/healthz", "/readyz", "/", "/v1/operations", "/v1/openapi.json", "/metrics"} {
		if resp := get(path); resp.StatusCode != 200 {
			t.Errorf("GET %s: %d", path, resp.StatusCode)
		}
	}
	a.eng.Close()

	// Everything configurable, configured.
	h.env["HOLDFAST_API_KEYS"] = "ops:s3cret-one"
	h.env["HOLDFAST_EMBEDDER"] = "none"
	h.env["HOLDFAST_NAMESPACE"] = "team-a"
	a = h.withServer(t.TempDir(), func(sc *serveConfig) {
		sc.mcpTools = "admin"
		sc.allowedOrigins = "http://localhost:6274, https://app.example.com"
	})
	if !a.secured || a.embedder != "none" {
		t.Errorf("configured app: secured=%v embedder=%s", a.secured, a.embedder)
	}
	if resp := get("/v1/operations"); resp.StatusCode != 401 {
		t.Errorf("without a key: %d", resp.StatusCode)
	}
	resp := get("/v1/operations", "Authorization", "Bearer s3cret-one", "Origin", "https://app.example.com")
	var listing map[string]any
	json.NewDecoder(resp.Body).Decode(&listing)
	if resp.StatusCode != 200 || listing["default_namespace"] != "team-a" || resp.Header.Get("Access-Control-Allow-Origin") != "https://app.example.com" {
		t.Errorf("with a key and an allowed origin: %d %v", resp.StatusCode, listing["default_namespace"])
	}
	if resp := get("/v1/operations", "Authorization", "Bearer s3cret-one", "Origin", "https://evil.example"); resp.StatusCode != 403 {
		t.Errorf("from another origin: %d", resp.StatusCode)
	}
	a.eng.Close()

	// Configuration mistakes are refused with a message naming the setting,
	// before the data directory is touched.
	for name, tc := range map[string]struct {
		env  map[string]string
		cfg  func(*serveConfig)
		want string
	}{
		"short API key":    {map[string]string{"HOLDFAST_API_KEYS": "short"}, nil, "HOLDFAST_API_KEYS"},
		"unknown tool set": {nil, func(sc *serveConfig) { sc.mcpTools = "everything" }, "core, all or admin"},
		"unknown embedder": {map[string]string{"HOLDFAST_EMBEDDER": "telepathy"}, nil, "unknown embedder"},
		"bad dimensions":   {map[string]string{"HOLDFAST_EMBEDDER_DIMS": "many"}, nil, "positive integer"},
		"bad fsync":        {map[string]string{"HOLDFAST_FSYNC": "sometimes"}, nil, "unknown sync policy"},
		"bad namespace":    {map[string]string{"HOLDFAST_NAMESPACE": "Not Valid"}, nil, "namespace"},
		"bad embedder URL": {map[string]string{"HOLDFAST_EMBEDDER": "openai", "HOLDFAST_EMBEDDER_URL": "localhost:11434"}, nil, "http://"},
	} {
		c := &cli{env: func(n string) string { return tc.env[n] }, stdout: io.Discard, stderr: io.Discard}
		dir := filepath.Join(t.TempDir(), "data")
		sc := serveConfig{mcpTools: "core"}
		sc.settings = c.envSettings(dir)
		if tc.cfg != nil {
			tc.cfg(&sc)
		}
		a, err := c.build(sc, slog.New(slog.NewTextHandler(io.Discard, nil)))
		if err == nil {
			a.eng.Close()
			t.Errorf("%s: accepted", name)
		} else if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error %q, want one containing %q", name, err, tc.want)
		}
	}

	for addr, want := range map[string]bool{
		"127.0.0.1:4653": false, "localhost:4653": false, "[::1]:4653": false,
		"0.0.0.0:4653": true, ":4653": true, "192.168.1.5:4653": true, "[::]:4653": true, "example.com:80": true,
	} {
		if exposed(addr) != want {
			t.Errorf("exposed(%q) = %v, want %v", addr, !want, want)
		}
	}
}

// rpc decodes the JSON-RPC responses a stdio session wrote.
func rpc(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
		if line == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("stdout carries something that is not a protocol message: %q", line)
		}
		out = append(out, m)
	}
	return out
}

const mcpSession = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{}}}
{"jsonrpc":"2.0","method":"notifications/initialized"}
{"jsonrpc":"2.0","id":2,"method":"tools/list"}
{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_add","arguments":{"content":"remembered over stdio"}}}
{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"memory_search","arguments":{}}}
`

func TestMCPCommand(t *testing.T) {
	h := newHarness(t)
	dir := t.TempDir()

	// Opening a data directory directly.
	h.stdin = mcpSession
	direct := h.ok("mcp", "--data", dir, "--namespace", "agent-1")
	msgs := rpc(t, direct.stdout)
	if len(msgs) != 4 || direct.stderr != "" {
		t.Fatalf("direct session: %d responses, stderr %q", len(msgs), direct.stderr)
	}
	coreTools := len(msgs[1]["result"].(map[string]any)["tools"].([]any))
	if !strings.Contains(direct.stdout, "remembered over stdio") || coreTools == 0 {
		t.Errorf("direct session output: %s", direct.stdout)
	}
	if n := h.ok("namespace_stats", "--data", dir, "--namespace", "agent-1").json(t); n["memories"] != float64(1) {
		t.Errorf("the session's namespace holds %v memories, want 1", n["memories"])
	}
	h.stdin = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"
	if all := rpc(t, h.ok("mcp", "--data", dir, "--tools", "admin").stdout); len(all[0]["result"].(map[string]any)["tools"].([]any)) <= coreTools {
		t.Error("--tools admin should offer more tools than the default")
	}

	// Relaying to a server, which several clients can share.
	h.env["HOLDFAST_API_KEYS"] = "ci:s3cret-one"
	h.env["HOLDFAST_API_KEY"] = "s3cret-one"
	h.withServer(dir, nil)
	h.stdin = mcpSession
	relayed := h.ok("mcp", "--url", "http://holdfast.test/", "--namespace", "agent-1")
	msgs = rpc(t, relayed.stdout)
	if len(msgs) != 4 {
		t.Fatalf("relayed session: %d responses: %s", len(msgs), relayed.stdout)
	}
	text := msgs[3]["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if strings.Count(text, "remembered over stdio") != 2 {
		t.Errorf("the relayed session should see both memories in agent-1: %s", text)
	}
	// With no flags, the environment decides; the URL outranks the directory.
	h.env["HOLDFAST_URL"] = "http://holdfast.test"
	h.env["HOLDFAST_DATA_DIR"] = dir
	h.stdin = `{"jsonrpc":"2.0","id":1,"method":"ping"}` + "\n"
	if r := h.ok("mcp"); len(rpc(t, r.stdout)) != 1 {
		t.Errorf("environment-selected relay: %q", r.stdout)
	}
	// A directory another process holds: the error explains the way out.
	if r := h.run("mcp", "--data", dir); r.code != exitFailed || !strings.Contains(r.stderr, "holdfast mcp --url") || r.stdout != "" {
		t.Errorf("a busy directory: exit %d, %s", r.code, r.stderr)
	}

	bare := newHarness(t)
	for name, args := range map[string][]string{
		"no target":      {"mcp"},
		"both targets":   {"mcp", "--url", "http://holdfast.test", "--data", dir},
		"bad tool set":   {"mcp", "--data", dir, "--tools", "everything"},
		"bad namespace":  {"mcp", "--data", dir, "--namespace", "Not Valid"},
		"bad URL":        {"mcp", "--url", "localhost:4653"},
		"stray argument": {"mcp", "--data", dir, "extra"},
	} {
		if r := bare.run(args...); r.code != exitUsage || r.stdout != "" || r.stderr == "" {
			t.Errorf("%s: exit %d, stdout %q, stderr %q", name, r.code, r.stdout, r.stderr)
		}
	}

	for _, tc := range []struct{ base, namespace, tools, want string }{
		{"http://localhost:4653", "", "", "http://localhost:4653/mcp"},
		{"http://localhost:4653/", "a", "", "http://localhost:4653/mcp?namespace=a"},
		{"https://holdfast.example.com/mcp", "a", "all", "https://holdfast.example.com/mcp?namespace=a&tools=all"},
		{"https://example.com/holdfast/", "", "admin", "https://example.com/holdfast/mcp?tools=admin"},
	} {
		if got, err := mcpEndpoint(tc.base, tc.namespace, tc.tools); err != nil || got != tc.want {
			t.Errorf("mcpEndpoint(%q, %q, %q) = %q, %v; want %q", tc.base, tc.namespace, tc.tools, got, err, tc.want)
		}
	}
}

func TestHealthcheck(t *testing.T) {
	h := newHarness(t)
	h.withServer(t.TempDir(), nil)
	if r := h.ok("healthcheck"); strings.TrimSpace(r.stdout) != "ok" {
		t.Errorf("healthcheck: %q", r.stdout)
	}
	h.http = &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	})}}
	if r := h.run("healthcheck", "--url", "http://holdfast.test"); r.code != exitFailed || !strings.Contains(r.stderr, "unhealthy") {
		t.Errorf("an unhealthy server: exit %d, %q", r.code, r.stderr)
	}

	// Inside the container the listen address says which port to probe.
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{nil, defaultURL},
		{map[string]string{"HOLDFAST_ADDR": "0.0.0.0:8080"}, "http://127.0.0.1:8080"},
		{map[string]string{"HOLDFAST_ADDR": "0.0.0.0:8080", "HOLDFAST_URL": "http://holdfast:4653"}, "http://holdfast:4653"},
	} {
		c := &cli{env: func(n string) string { return tc.env[n] }}
		if got := c.healthURL(); got != tc.want {
			t.Errorf("healthURL with %v = %q, want %q", tc.env, got, tc.want)
		}
	}
}

// A setting that is not valid is the user's to fix: it must not be reported
// as internal (which the docs say means a bug in Holdfast), and it must name
// the environment variable, since commands like memory_add have no flag for it.
func TestBadSettingIsInvalidArgument(t *testing.T) {
	for name, value := range map[string]string{
		"HOLDFAST_RETAIN_FOR":     "bogus",
		"HOLDFAST_FSYNC":          "sometimes",
		"HOLDFAST_EMBEDDER":       "magic",
		"HOLDFAST_SNAPSHOT_EVERY": "-3",
		"HOLDFAST_VECTOR_INDEX":   "fast",
		"HOLDFAST_MAX_NAMESPACES": "0",
	} {
		h := newHarness(t)
		h.env[name] = value
		r := h.run("namespace_stats", "--data", t.TempDir())
		if r.code == exitOK || !strings.Contains(r.stdout+r.stderr, `"invalid_argument"`) || !strings.Contains(r.stdout+r.stderr, "$"+name) {
			t.Errorf("%s=%s: exit %d, want an invalid_argument error naming $%s\nstdout: %s\nstderr: %s", name, value, r.code, name, r.stdout, r.stderr)
		}
	}
}

// A release binary (VERSION set from the tag), "go install ...@v0.1.0" and
// "make build" from a tagged checkout must all report the same version as
// the Docker image and the SDKs.
func TestVersionFrom(t *testing.T) {
	cases := []struct{ linked, module, want string }{
		{"0.1.0", "", "0.1.0"},  // release build: VERSION=0.1.0
		{"v0.1.0", "", "0.1.0"}, // make build: git describe gives the tag
		{"v0.1.0-3-gabc1234-dirty", "", "0.1.0-3-gabc1234-dirty"},
		{"dev", "v0.1.0", "0.1.0"}, // go install ...@v0.1.0
		{"dev", "(devel)", "dev"},  // go build in a clone
		{"dev", "", "dev"},
		{"abc1234", "", "abc1234"}, // git describe with no tag yet
		{"vNext", "", "vNext"},     // only a "v" before a digit is a tag prefix
	}
	for _, c := range cases {
		if got := versionFrom(c.linked, c.module); got != c.want {
			t.Errorf("versionFrom(%q, %q) = %q, want %q", c.linked, c.module, got, c.want)
		}
	}
}

// Every setting holdfast serve reads is in the README's configuration table,
// which scripts/e2e.py also holds docker-compose.yml and .env.example to.
// A new flag that is not documented there fails here.
func TestEverySettingIsInTheReadme(t *testing.T) {
	readme, err := os.ReadFile(filepath.Join("..", "..", "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, table, ok := strings.Cut(string(readme), "| Variable | Default | Meaning |")
	if !ok {
		t.Fatal("README.md has no configuration table")
	}
	table, _, _ = strings.Cut(table, "\n\n")
	documented := map[string]bool{}
	for _, row := range strings.Split(table, "\n") {
		cells := strings.Split(row, "|")
		if len(cells) < 2 {
			continue
		}
		var first string
		for _, m := range regexp.MustCompile("`([A-Z_]+)`").FindAllStringSubmatch(cells[1], -1) {
			name := m[1]
			if strings.HasPrefix(name, "_") { // `HOLDFAST_EMBEDDER_URL` `_MODEL`
				name = first[:strings.LastIndex(first, "_")] + name
			} else {
				first = name
			}
			documented[name] = true
		}
	}
	h := newHarness(t)
	help := h.ok("serve", "--help").stdout
	read := regexp.MustCompile(`\$(HOLDFAST_[A-Z_]+)`).FindAllStringSubmatch(help, -1)
	if len(read) < 10 {
		t.Fatalf("found only %d settings in serve --help:\n%s", len(read), help)
	}
	for _, m := range read {
		if !documented[m[1]] {
			t.Errorf("serve reads $%s, but the README's configuration table does not list it", m[1])
		}
	}
}
