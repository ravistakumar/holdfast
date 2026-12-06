package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ravistakumar/holdfast/api"
	"github.com/ravistakumar/holdfast/embed"
	"github.com/ravistakumar/holdfast/engine"
)

func newServer(t *testing.T, tools string) *Server {
	t.Helper()
	eng, err := engine.Open(engine.Options{Dir: t.TempDir(), Embedder: embed.NewHash(64), Sync: engine.SyncNever})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	s, err := New(Options{Service: api.New(eng, api.Options{}), Version: "test", Tools: tools})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// message is a decoded JSON-RPC response.
type message struct {
	ID     any            `json:"id"`
	Result map[string]any `json:"result"`
	Error  *struct {
		Code    int            `json:"code"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	} `json:"error"`
}

func decode(t *testing.T, raw []byte) message {
	t.Helper()
	var m message
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("response is not JSON: %q", raw)
	}
	return m
}

// stdio runs a whole stdio session and returns the responses in order.
func stdio(t *testing.T, serve func(ctx context.Context, in *strings.Reader, out *bytes.Buffer) error, lines ...string) []message {
	t.Helper()
	var out bytes.Buffer
	if err := serve(context.Background(), strings.NewReader(strings.Join(lines, "\n")+"\n"), &out); err != nil {
		t.Fatalf("stdio session: %v", err)
	}
	var msgs []message
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		if line != "" {
			msgs = append(msgs, decode(t, []byte(line)))
		}
	}
	return msgs
}

// toolText returns the JSON a tool call answered with.
func toolText(t *testing.T, m message) (payload map[string]any, isError bool) {
	t.Helper()
	if m.Error != nil {
		t.Fatalf("tool call failed at the protocol level: %+v", m.Error)
	}
	content := m.Result["content"].([]any)
	if len(content) != 1 || content[0].(map[string]any)["type"] != "text" {
		t.Fatalf("tool result content: %v", content)
	}
	if err := json.Unmarshal([]byte(content[0].(map[string]any)["text"].(string)), &payload); err != nil {
		t.Fatalf("tool result text is not JSON: %v", content[0])
	}
	return payload, m.Result["isError"].(bool)
}

// The handshake-era protocol, as today's clients speak it.
func TestLegacySessionOverStdio(t *testing.T) {
	s := newServer(t, "")
	serve := func(ctx context.Context, in *strings.Reader, out *bytes.Buffer) error {
		return s.ServeStdio(ctx, in, out)
	}
	msgs := stdio(t, serve,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"test","version":"0"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"memory_add","arguments":{"content":"The staging database is called pg-stage-2","entities":[{"type":"service","name":"staging db"}]}}}`,
		`{"jsonrpc":"2.0","id":"five","method":"tools/call","params":{"name":"memory_search","arguments":{"query":"what is the staging database called?"}}}`,
		`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"memory_add","arguments":{"text":"wrong field"}}}`,
		`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"namespace_delete","arguments":{}}}`,
		`{"jsonrpc":"2.0","id":8,"method":"resources/list"}`,
		`[{"jsonrpc":"2.0","id":9,"method":"ping"}]`,
		`{not json`,
		`{"jsonrpc":"2.0","id":10,"result":{}}`,
	)
	if len(msgs) != 10 {
		t.Fatalf("got %d responses, want 10 (the notification and the stray response get none)", len(msgs))
	}

	init := msgs[0].Result
	if init["protocolVersion"] != "2025-06-18" || init["serverInfo"].(map[string]any)["name"] != "holdfast" ||
		!strings.Contains(init["instructions"].(string), "context_get") || init["capabilities"].(map[string]any)["tools"] == nil {
		t.Fatalf("initialize result: %v", init)
	}
	if _, modern := init["resultType"]; modern {
		t.Fatal("a legacy response carries modern fields")
	}
	if len(msgs[1].Result) != 0 || msgs[1].Error != nil {
		t.Fatalf("ping: %+v", msgs[1])
	}

	tools := msgs[2].Result["tools"].([]any)
	names := map[string]map[string]any{}
	for _, tool := range tools {
		tl := tool.(map[string]any)
		names[tl["name"].(string)] = tl
	}
	if len(tools) < 8 || names["memory_search"] == nil || names["context_get"] == nil || names["namespace_delete"] != nil || names["memory_get"] != nil {
		t.Fatalf("core tool set: %d tools", len(tools))
	}
	search := names["memory_search"]
	if search["inputSchema"].(map[string]any)["type"] != "object" || search["description"] == "" ||
		search["annotations"].(map[string]any)["readOnlyHint"] != true || search["annotations"].(map[string]any)["openWorldHint"] != false {
		t.Fatalf("memory_search tool: %v", search)
	}
	if names["memory_delete"]["annotations"].(map[string]any)["destructiveHint"] != true {
		t.Fatal("memory_delete is not marked destructive")
	}

	added, isErr := toolText(t, msgs[3])
	if isErr || !strings.HasPrefix(added["memory"].(map[string]any)["id"].(string), "mem_") {
		t.Fatalf("memory_add: %v", added)
	}
	found, isErr := toolText(t, msgs[4])
	if isErr || msgs[4].ID != "five" || len(found["memories"].([]any)) != 1 {
		t.Fatalf("memory_search: %v", found)
	}

	// A tool that rejects its arguments answers in-band, where the model can read it.
	bad, isErr := toolText(t, msgs[5])
	if !isErr || bad["error"].(map[string]any)["code"] != "invalid_argument" || !strings.Contains(bad["error"].(map[string]any)["message"].(string), "Valid fields") {
		t.Fatalf("invalid arguments: %v", bad)
	}
	// Protocol-level failures use JSON-RPC errors.
	for i, want := range map[int]int{6: codeInvalidParams, 7: codeMethodNotFound, 8: codeInvalidRequest, 9: codeParseError} {
		if msgs[i].Error == nil || msgs[i].Error.Code != want {
			t.Errorf("response %d: %+v, want error %d", i, msgs[i], want)
		}
	}
	if !strings.Contains(msgs[6].Error.Message, "Unknown tool: namespace_delete") {
		t.Errorf("a tool outside the offered set should be unknown: %q", msgs[6].Error.Message)
	}
}

func TestLegacyVersionNegotiation(t *testing.T) {
	s := newServer(t, "")
	for requested, want := range map[string]string{"2024-11-05": "2024-11-05", "2025-11-25": "2025-11-25", "1999-01-01": LegacyVersions[0], "": LegacyVersions[0]} {
		rep := s.handle(context.Background(), []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":%q}}`, requested)), conn{tools: ToolsCore})
		if got := decode(t, rep.body).Result["protocolVersion"]; got != want {
			t.Errorf("initialize with %q negotiated %v, want %s", requested, got, want)
		}
	}
}

const modernMeta = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28","io.modelcontextprotocol/clientCapabilities":{}}`

// post sends one message over the HTTP transport.
func post(t *testing.T, s *Server, target, body string, headers map[string]string) (*httptest.ResponseRecorder, message) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	var m message
	if rec.Body.Len() > 0 && strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		m = decode(t, rec.Body.Bytes())
	}
	return rec, m
}

func modernHeaders(method, name string) map[string]string {
	h := map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": method}
	if name != "" {
		h["Mcp-Name"] = name
	}
	return h
}

// The stateless protocol of revision 2026-07-28.
func TestModernProtocolOverHTTP(t *testing.T) {
	s := newServer(t, "")

	// A client that knows nothing yet can ask what the server speaks.
	rec, m := post(t, s, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"server/discover"}`, nil)
	if rec.Code != 200 || m.Result["resultType"] != "complete" || m.Result["supportedVersions"].([]any)[0] != "2026-07-28" ||
		m.Result["cacheScope"] != "public" || m.Result["ttlMs"] == nil || !strings.Contains(m.Result["instructions"].(string), "memory_add") ||
		m.Result["_meta"].(map[string]any)[metaServerInfo].(map[string]any)["name"] != "holdfast" {
		t.Fatalf("server/discover: %d %v", rec.Code, m.Result)
	}

	rec, m = post(t, s, "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{`+modernMeta+`}}`, modernHeaders("tools/list", ""))
	if rec.Code != 200 || m.Result["resultType"] != "complete" || m.Result["cacheScope"] != "public" || m.Result["ttlMs"] == nil || len(m.Result["tools"].([]any)) < 8 {
		t.Fatalf("tools/list: %d %v", rec.Code, m)
	}

	call := `{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"state_put","arguments":{"key":"plan","value":{"step":1}},` + modernMeta + `}}`
	rec, m = post(t, s, "/mcp", call, modernHeaders("tools/call", "state_put"))
	doc, isErr := toolText(t, m)
	if rec.Code != 200 || isErr || m.Result["resultType"] != "complete" || doc["document"].(map[string]any)["version"] != float64(1) {
		t.Fatalf("tools/call: %d %v", rec.Code, m)
	}
	// The tool name may arrive base64-encoded in the header.
	rec, m = post(t, s, "/mcp", call, modernHeaders("tools/call", "=?base64?c3RhdGVfcHV0?="))
	if doc, _ := toolText(t, m); rec.Code != 200 || doc["document"].(map[string]any)["version"] != float64(2) {
		t.Fatalf("tools/call with an encoded Mcp-Name: %d %v", rec.Code, m)
	}

	// Each of the transport's requirements is enforced with the code the spec names.
	for name, tc := range map[string]struct {
		body    string
		headers map[string]string
		status  int
		code    int
	}{
		"missing version header":   {call, map[string]string{"Mcp-Method": "tools/call", "Mcp-Name": "state_put"}, 400, codeHeaderMismatch},
		"missing method header":    {call, map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Name": "state_put"}, 400, codeHeaderMismatch},
		"missing name header":      {call, modernHeaders("tools/call", ""), 400, codeHeaderMismatch},
		"wrong method header":      {call, modernHeaders("tools/list", "state_put"), 400, codeHeaderMismatch},
		"wrong name header":        {call, modernHeaders("tools/call", "state_get"), 400, codeHeaderMismatch},
		"header and body disagree": {strings.Replace(call, "2026-07-28", "2027-01-01", 1), modernHeaders("tools/call", "state_put"), 400, codeUnsupportedVers},
		"missing capabilities":     {`{"jsonrpc":"2.0","id":4,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}}}`, modernHeaders("tools/list", ""), 400, codeInvalidParams},
		"modern header, no _meta":  {`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`, modernHeaders("tools/list", ""), 400, codeInvalidParams},
		"unknown method":           {`{"jsonrpc":"2.0","id":4,"method":"prompts/list","params":{` + modernMeta + `}}`, modernHeaders("prompts/list", ""), 404, codeMethodNotFound},
		"unknown tool":             {strings.Replace(call, "state_put", "nope", 1), modernHeaders("tools/call", "nope"), 200, codeInvalidParams},
		"legacy unknown version":   {`{"jsonrpc":"2.0","id":4,"method":"tools/list"}`, map[string]string{"MCP-Protocol-Version": "1999-01-01"}, 400, codeInvalidRequest},
	} {
		rec, m := post(t, s, "/mcp", tc.body, tc.headers)
		if rec.Code != tc.status || m.Error == nil || m.Error.Code != tc.code {
			t.Errorf("%s: HTTP %d, %+v; want HTTP %d with error %d", name, rec.Code, m.Error, tc.status, tc.code)
		}
	}
	// An unsupported version is answered with the versions that would work.
	rec, m = post(t, s, "/mcp", strings.ReplaceAll(call, "2026-07-28", "2030-01-01"),
		map[string]string{"MCP-Protocol-Version": "2030-01-01", "Mcp-Method": "tools/call", "Mcp-Name": "state_put"})
	if rec.Code != 400 || m.Error.Code != codeUnsupportedVers || m.Error.Data["requested"] != "2030-01-01" || m.Error.Data["supported"].([]any)[0] != "2026-07-28" {
		t.Fatalf("unsupported version: %d %+v", rec.Code, m.Error)
	}

	// Notifications are accepted without a body; there is no stream to open.
	if rec, _ := post(t, s, "/mcp", `{"jsonrpc":"2.0","method":"notifications/cancelled","params":{`+modernMeta+`}}`, modernHeaders("notifications/cancelled", "")); rec.Code != 202 || rec.Body.Len() != 0 {
		t.Fatalf("notification: %d %q", rec.Code, rec.Body)
	}
	for _, method := range []string{http.MethodGet, http.MethodDelete} {
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, httptest.NewRequest(method, "/mcp", nil))
		if rec.Code != http.StatusMethodNotAllowed || rec.Header().Get("Allow") != "POST" {
			t.Fatalf("%s /mcp: %d", method, rec.Code)
		}
	}
}

// The tool set a server is configured with is the most any connection gets:
// a connection can ask for less, never for more. Otherwise an operator's
// decision to keep destructive tools away from agents could be undone by
// editing a client's URL.
func TestToolSetIsACeiling(t *testing.T) {
	const list = `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`
	count := func(s *Server, target string) int {
		t.Helper()
		rec, m := post(t, s, target, list, nil)
		if rec.Code != 200 {
			t.Fatalf("%s: status %d: %s", target, rec.Code, rec.Body)
		}
		return len(m.Result["tools"].([]any))
	}
	coreServer, allServer, adminServer := newServer(t, ""), newServer(t, ToolsAll), newServer(t, ToolsAdmin)
	core, all, admin := count(coreServer, "/mcp"), count(allServer, "/mcp"), count(adminServer, "/mcp")
	if !(core < all && all < admin) {
		t.Fatalf("tool sets are not nested: core %d, all %d, admin %d", core, all, admin)
	}

	// Asking for less than the server offers narrows the connection.
	for _, c := range []struct {
		server *Server
		target string
		want   int
	}{
		{adminServer, "/mcp?tools=admin", admin},
		{adminServer, "/mcp?tools=all", all},
		{adminServer, "/mcp?tools=core", core},
		{allServer, "/mcp?tools=all", all},
		{allServer, "/mcp?tools=core", core},
		{coreServer, "/mcp?tools=core", core},
	} {
		if got := count(c.server, c.target); got != c.want {
			t.Errorf("%s offered %d tools, want %d", c.target, got, c.want)
		}
	}

	// Asking for more is refused outright, with a message that says why.
	for _, c := range []struct {
		server *Server
		target string
	}{
		{coreServer, "/mcp?tools=all"},
		{coreServer, "/mcp?tools=admin"},
		{allServer, "/mcp?tools=admin"},
	} {
		rec, _ := post(t, c.server, c.target, list, nil)
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", c.target, rec.Code)
		}
		if body := rec.Body.String(); !strings.Contains(body, "at most") || !strings.Contains(body, "HOLDFAST_MCP_TOOLS") {
			t.Errorf("%s: the refusal does not explain itself: %q", c.target, body)
		}
	}
	// An unset tool set is reported as the default it stands for, so the
	// operator reading the refusal learns which set they are on.
	if rec, _ := post(t, coreServer, "/mcp?tools=all", list, nil); !strings.Contains(rec.Body.String(), `at most the "core" tool set`) {
		t.Errorf("an unset tool set is not named core in the refusal: %q", rec.Body.String())
	}

	// A narrowed connection cannot call what it was not offered.
	drop := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"namespace_delete","arguments":{"namespace":"default","confirm":"default"}}}`
	if _, m := post(t, adminServer, "/mcp?tools=core", drop, nil); m.Error == nil {
		t.Fatalf("an operator-level tool was callable on a connection narrowed to core: %+v", m.Result)
	}
	if _, m := post(t, coreServer, "/mcp", drop, nil); m.Error == nil {
		t.Fatalf("an operator-level tool was callable on a core server: %+v", m.Result)
	}

	if rec, _ := post(t, coreServer, "/mcp?tools=everything", list, nil); rec.Code != 400 {
		t.Fatalf("invalid tool set: %d", rec.Code)
	}
}

func TestConnectionOptions(t *testing.T) {
	s := newServer(t, "")

	// ?namespace pins a connection's calls to one namespace.
	add := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"memory_add","arguments":{"content":"only in project-x"}}}`
	post(t, s, "/mcp?namespace=project-x", add, nil)
	search := `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_search","arguments":{}}}`
	_, m := post(t, s, "/mcp?namespace=project-x", search, nil)
	if got, _ := toolText(t, m); len(got["memories"].([]any)) != 1 {
		t.Fatalf("pinned namespace: %v", got)
	}
	_, m = post(t, s, "/mcp", search, nil)
	if got, _ := toolText(t, m); len(got["memories"].([]any)) != 0 {
		t.Fatalf("default namespace sees the pinned namespace's data: %v", got)
	}
	if rec, _ := post(t, s, "/mcp?namespace=Not%20Valid", search, nil); rec.Code != 400 {
		t.Fatalf("invalid namespace: %d", rec.Code)
	}
	if _, err := New(Options{Tools: "bogus"}); err == nil {
		t.Fatal("an invalid tool set was accepted")
	}
}

// handlerTransport serves HTTP requests from a handler directly, so the
// relay can be tested without opening a socket.
type handlerTransport struct {
	handler http.Handler
	seen    []http.Header
}

func (h *handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h.seen = append(h.seen, r.Header.Clone())
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, r)
	return rec.Result(), nil
}

func TestRelay(t *testing.T) {
	s := newServer(t, "")
	transport := &handlerTransport{handler: s}
	relay := &Relay{URL: "http://holdfast.test/mcp", APIKey: "s3cret-key", Client: &http.Client{Transport: transport}}
	serve := func(ctx context.Context, in *strings.Reader, out *bytes.Buffer) error {
		return relay.Serve(ctx, in, out)
	}

	msgs := stdio(t, serve,
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"memory_add","arguments":{"content":"relayed"}}}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"memory_search","arguments":{},`+modernMeta+`}}`,
	)
	if len(msgs) != 3 {
		t.Fatalf("got %d responses, want 3", len(msgs))
	}
	if msgs[0].Result["protocolVersion"] != "2025-11-25" {
		t.Fatalf("relayed initialize: %v", msgs[0])
	}
	if found, isErr := toolText(t, msgs[2]); isErr || len(found["memories"].([]any)) != 1 || msgs[2].Result["resultType"] != "complete" {
		t.Fatalf("relayed modern call: %v", msgs[2])
	}
	// The relay adds the credentials and the headers the modern transport needs.
	last := transport.seen[len(transport.seen)-1]
	if last.Get("Authorization") != "Bearer s3cret-key" || last.Get("MCP-Protocol-Version") != "2026-07-28" ||
		last.Get("Mcp-Method") != "tools/call" || last.Get("Mcp-Name") != "memory_search" {
		t.Fatalf("relayed headers: %v", last)
	}
	if transport.seen[0].Get("Mcp-Method") != "" {
		t.Fatal("legacy messages should not get modern headers")
	}

	// When the server cannot be reached or refuses, the client gets a
	// readable error instead of silence.
	down := &Relay{URL: "http://holdfast.test/mcp", Client: &http.Client{Transport: failing{}}}
	msgs = stdio(t, func(ctx context.Context, in *strings.Reader, out *bytes.Buffer) error {
		return down.Serve(ctx, in, out)
	},
		`{"jsonrpc":"2.0","id":7,"method":"tools/list"}`, `{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	if len(msgs) != 1 || msgs[0].Error == nil || !strings.Contains(msgs[0].Error.Message, "cannot reach") || msgs[0].ID != float64(7) {
		t.Fatalf("unreachable server: %+v", msgs)
	}
	// The message goes to a model; a password in the URL must not.
	withPassword := &Relay{URL: "http://agent:hunter2@holdfast.test/mcp", Client: &http.Client{Transport: failing{}}}
	msgs = stdio(t, func(ctx context.Context, in *strings.Reader, out *bytes.Buffer) error {
		return withPassword.Serve(ctx, in, out)
	}, `{"jsonrpc":"2.0","id":9,"method":"tools/list"}`)
	if len(msgs) != 1 || msgs[0].Error == nil || strings.Contains(msgs[0].Error.Message, "hunter2") ||
		!strings.Contains(msgs[0].Error.Message, "holdfast.test") {
		t.Fatalf("a password in the URL was shown: %+v", msgs)
	}
	refused := &Relay{URL: "http://holdfast.test/mcp", Client: &http.Client{Transport: &handlerTransport{handler: http.HandlerFunc(
		func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":{"code":"unauthenticated","message":"the API key is not valid"}}`))
		})}}}
	msgs = stdio(t, func(ctx context.Context, in *strings.Reader, out *bytes.Buffer) error {
		return refused.Serve(ctx, in, out)
	},
		`{"jsonrpc":"2.0","id":8,"method":"tools/list"}`)
	if len(msgs) != 1 || msgs[0].Error == nil || !strings.Contains(msgs[0].Error.Message, "the API key is not valid") {
		t.Fatalf("refused request: %+v", msgs)
	}
}

type failing struct{}

func (failing) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("connection refused")
}
