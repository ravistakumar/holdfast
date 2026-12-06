package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ravistakumar/holdfast/api"
	"github.com/ravistakumar/holdfast/client"
	"github.com/ravistakumar/holdfast/embed"
	"github.com/ravistakumar/holdfast/engine"
	"github.com/ravistakumar/holdfast/server"
)

// handlerTransport answers HTTP requests from a handler directly, so the
// client is tested against the real server without opening a socket.
type handlerTransport struct {
	handler http.Handler
	last    *http.Request
}

func (h *handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	h.last = r
	rec := httptest.NewRecorder()
	h.handler.ServeHTTP(rec, r)
	return rec.Result(), nil
}

func newClient(t *testing.T, apiKeys string) (*client.Client, *handlerTransport) {
	t.Helper()
	eng, err := engine.Open(engine.Options{Dir: t.TempDir(), Embedder: embed.NewHash(64), Sync: engine.SyncNever})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	auth, err := server.ParseKeys(apiKeys)
	if err != nil {
		t.Fatal(err)
	}
	srv := server.New(server.Options{Service: api.New(eng, api.Options{}), Authenticator: auth})
	transport := &handlerTransport{handler: srv}
	c := client.New("http://holdfast.test/")
	c.HTTP = &http.Client{Transport: transport}
	return c, transport
}

func TestClientAgainstServer(t *testing.T) {
	c, transport := newClient(t, "")
	ctx := context.Background()

	mem, err := c.AddMemory(ctx, engine.MemoryInput{
		Content:  "Ada prefers TypeScript for new services",
		Kind:     "preference",
		Entities: []engine.EntityRef{{Type: "person", Name: "Ada"}},
	})
	if err != nil || !strings.HasPrefix(mem.ID, "mem_") || len(mem.Entities) != 1 {
		t.Fatalf("AddMemory: %+v, %v", mem, err)
	}
	if transport.last.URL.String() != "http://holdfast.test/v1/memory_add" || transport.last.Header.Get("Authorization") != "" {
		t.Errorf("request went to %s", transport.last.URL)
	}

	found, err := c.SearchMemories(ctx, engine.MemoryQuery{Query: "which language does Ada like?"})
	if err != nil || len(found.Memories) != 1 || found.Memories[0].ID != mem.ID {
		t.Fatalf("SearchMemories: %+v, %v", found, err)
	}
	content := "Ada prefers Go for new services"
	updated, err := c.UpdateMemory(ctx, engine.MemoryPatch{ID: mem.ID, Content: &content})
	if err != nil || updated.Content != content {
		t.Fatalf("UpdateMemory: %+v, %v", updated, err)
	}

	// State with compare-and-swap.
	doc, err := c.PutState(ctx, engine.StatePut{Key: "plan", Value: json.RawMessage(`{"step":1}`)})
	if err != nil || doc.Version != 1 {
		t.Fatalf("PutState: %+v, %v", doc, err)
	}
	stale := uint64(7)
	_, err = c.PutState(ctx, engine.StatePut{Key: "plan", Value: json.RawMessage(`{"step":2}`), IfVersion: &stale})
	var apiErr *engine.Error
	if !errors.As(err, &apiErr) || apiErr.Code != engine.CodeVersionConflict || apiErr.Details["current_version"] != float64(1) {
		t.Fatalf("a lost race should be a version_conflict carrying the current version: %v", err)
	}
	got, err := c.GetState(ctx, "", "plan")
	if err != nil || string(got.Value) != `{"step":1}` {
		t.Fatalf("GetState: %+v, %v", got, err)
	}
	if _, err := c.GetState(ctx, "", "missing"); engine.CodeOf(err) != engine.CodeNotFound {
		t.Fatalf("GetState of a missing key: %v", err)
	}
	page, err := c.ListState(ctx, engine.StateQuery{})
	if err != nil || len(page.Documents) != 1 {
		t.Fatalf("ListState: %+v, %v", page, err)
	}

	// Events and entities.
	ev, err := c.AppendEvent(ctx, engine.EventInput{Type: "tool_call", Tool: "search", Session: "s1", Payload: json.RawMessage(`{"q":"x"}`)})
	if err != nil || !strings.HasPrefix(ev.ID, "evt_") {
		t.Fatalf("AppendEvent: %+v, %v", ev, err)
	}
	events, err := c.ListEvents(ctx, engine.EventQuery{Session: "s1"})
	if err != nil || len(events.Events) != 1 {
		t.Fatalf("ListEvents: %+v, %v", events, err)
	}
	res, err := c.ResolveEntity(ctx, engine.EntityResolve{Type: "person", Name: "ada"})
	if err != nil || res.Created || res.Entity == nil || res.Entity.Name != "Ada" {
		t.Fatalf("ResolveEntity should find the entity memory_add created: %+v, %v", res, err)
	}

	// One call for everything a task needs.
	work, err := c.Context(ctx, engine.ContextQuery{Query: "Ada's language preference", Session: "s1", Keys: []string{"plan"}})
	if err != nil || len(work.Memories) != 1 || len(work.Events) != 1 || len(work.State) != 1 {
		t.Fatalf("Context: %+v, %v", work, err)
	}

	// Deletes report whether there was anything to delete.
	if ok, err := c.DeleteMemory(ctx, mem.ID); err != nil || !ok {
		t.Fatalf("DeleteMemory: %v, %v", ok, err)
	}
	if ok, err := c.DeleteMemory(ctx, mem.ID); err != nil || ok {
		t.Fatalf("DeleteMemory again: %v, %v", ok, err)
	}
	if ok, err := c.DeleteState(ctx, "", "plan"); err != nil || !ok {
		t.Fatalf("DeleteState: %v, %v", ok, err)
	}

	// Call reaches every operation, including those without a typed method.
	var stats engine.NamespaceStats
	if err := c.Call(ctx, "namespace_stats", nil, &stats); err != nil || stats.Events != 1 || stats.Memories != 0 {
		t.Fatalf("namespace_stats: %+v, %v", stats, err)
	}
	if err := c.Call(ctx, "no_such_operation", nil, nil); engine.CodeOf(err) != engine.CodeUnknownOperation {
		t.Fatalf("unknown operation: %v", err)
	}
	if err := c.Healthy(ctx); err != nil {
		t.Fatalf("Healthy: %v", err)
	}
}

func TestClientNamespaces(t *testing.T) {
	c, transport := newClient(t, "")
	ctx := context.Background()
	alpha, beta := c.In("alpha"), c.In("beta")

	if _, err := alpha.AddMemory(ctx, engine.MemoryInput{Content: "alpha's secret"}); err != nil {
		t.Fatal(err)
	}
	if transport.last.URL.Query().Get("namespace") != "alpha" {
		t.Errorf("request went to %s", transport.last.URL)
	}
	count := func(c *client.Client) int {
		t.Helper()
		found, err := c.SearchMemories(ctx, engine.MemoryQuery{})
		if err != nil {
			t.Fatal(err)
		}
		return len(found.Memories)
	}
	if count(alpha) != 1 || count(beta) != 0 || count(c) != 0 {
		t.Errorf("namespaces are not isolated: alpha %d, beta %d, default %d", count(alpha), count(beta), count(c))
	}
	// Operations that span namespaces work from a namespaced client too.
	var list struct {
		Namespaces []engine.NamespaceInfo `json:"namespaces"`
	}
	if err := alpha.Call(ctx, "namespace_list", nil, &list); err != nil || len(list.Namespaces) != 1 || list.Namespaces[0].Name != "alpha" {
		t.Errorf("namespace_list: %+v, %v", list, err)
	}
	if c.Namespace != "" {
		t.Error("In changed the client it was called on")
	}
}

func TestClientAuthentication(t *testing.T) {
	c, transport := newClient(t, "ci:s3cret-one")
	ctx := context.Background()

	_, err := c.AddMemory(ctx, engine.MemoryInput{Content: "x"})
	if engine.CodeOf(err) != engine.CodeUnauthenticated {
		t.Fatalf("no key: %v", err)
	}
	c.APIKey = "s3cret-one"
	if _, err := c.AddMemory(ctx, engine.MemoryInput{Content: "x"}); err != nil {
		t.Fatalf("with a key: %v", err)
	}
	if transport.last.Header.Get("Authorization") != "Bearer s3cret-one" {
		t.Error("the key was not sent as a bearer token")
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Failures that do not come from Holdfast still surface as typed errors.
func TestClientTransportFailures(t *testing.T) {
	ctx := context.Background()
	answer := func(status int, body string) *client.Client {
		c := client.New("http://holdfast.test")
		c.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.WriteHeader(status)
			rec.WriteString(body)
			return rec.Result(), nil
		})}
		return c
	}

	err := answer(502, "<html>Bad Gateway</html>").Call(ctx, "memory_search", nil, nil)
	if engine.CodeOf(err) != engine.CodeUnavailable || !strings.Contains(err.Error(), "Bad Gateway") {
		t.Errorf("a proxy error: %v", err)
	}
	err = answer(404, "not found").Call(ctx, "memory_search", nil, nil)
	if engine.CodeOf(err) != engine.CodeInternal || !strings.Contains(err.Error(), "404") {
		t.Errorf("a non-Holdfast 404: %v", err)
	}
	var out map[string]any
	err = answer(200, "<html>hello</html>").Call(ctx, "memory_search", nil, &out)
	if engine.CodeOf(err) != engine.CodeInternal || !strings.Contains(err.Error(), "is http://holdfast.test a Holdfast server?") {
		t.Errorf("a non-JSON success: %v", err)
	}

	down := client.New("http://holdfast.test")
	down.HTTP = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}
	if err := down.Call(ctx, "memory_search", nil, nil); engine.CodeOf(err) != engine.CodeUnavailable || !strings.Contains(err.Error(), "cannot reach Holdfast") {
		t.Errorf("unreachable server: %v", err)
	}
	if err := down.Healthy(ctx); err == nil {
		t.Error("Healthy should fail when the server is unreachable")
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := down.Call(cancelled, "memory_search", nil, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled call: %v", err)
	}
	if err := client.New("http://holdfast.test").Call(ctx, "memory_add", map[string]any{"bad": func() {}}, nil); engine.CodeOf(err) != engine.CodeInvalidArgument {
		t.Errorf("unencodable arguments: %v", err)
	}
}
