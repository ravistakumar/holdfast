// Package client is a Go client for a Holdfast server.
//
//	c := client.New("http://localhost:4653")
//	mem, err := c.AddMemory(ctx, engine.MemoryInput{Content: "Ada prefers TypeScript"})
//	hits, err := c.SearchMemories(ctx, engine.MemoryQuery{Query: "what does Ada like?"})
//
// Every operation the server offers is reachable through Call; the typed
// methods are conveniences over it for the common ones. Requests and results
// use the engine package's types, which are the server's own, so the client
// cannot disagree with the server about a field.
//
// A failed call returns an *engine.Error. Branch on its Code:
//
//	if engine.CodeOf(err) == engine.CodeVersionConflict { /* read again, retry */ }
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ravistakumar/holdfast/engine"
	"github.com/ravistakumar/holdfast/internal/jsonx"
)

// Client calls a Holdfast server over HTTP. The zero value is not usable; set
// BaseURL or use New. A Client is safe for concurrent use.
type Client struct {
	// BaseURL is the server's address, for example http://localhost:4653.
	BaseURL string
	// APIKey is sent as a bearer token when non-empty.
	APIKey string
	// Namespace is used by calls whose arguments name none. Empty means the
	// server's default namespace.
	Namespace string
	// HTTP is the client used for requests. Nil means a client with a
	// one-minute timeout.
	HTTP *http.Client
}

// New returns a Client for the server at baseURL.
func New(baseURL string) *Client { return &Client{BaseURL: baseURL} }

// In returns a copy of the client that works in the given namespace.
func (c *Client) In(namespace string) *Client {
	cp := *c
	cp.Namespace = namespace
	return &cp
}

var defaultHTTP = &http.Client{Timeout: time.Minute}

// maxResponse bounds how much of a response is read.
const maxResponse = 256 << 20

// Call runs an operation. args is encoded as the JSON object of arguments
// (nil means none) and the response is decoded into result (nil discards it).
// Operation names and their arguments are listed in docs/api.md and served at
// GET /v1/operations.
func (c *Client) Call(ctx context.Context, operation string, args, result any) error {
	body := []byte("{}")
	if args != nil {
		var err error
		if body, err = jsonx.Marshal(args); err != nil {
			return engine.Errorf(engine.CodeInvalidArgument, "arguments of %s could not be encoded: %v", operation, err)
		}
	}
	target := strings.TrimRight(c.BaseURL, "/") + "/v1/" + url.PathEscape(operation)
	if c.Namespace != "" {
		target += "?namespace=" + url.QueryEscape(c.Namespace)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return engine.Errorf(engine.CodeInvalidArgument, "the server address %q is not valid: %v", c.BaseURL, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = defaultHTTP
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return engine.Errorf(engine.CodeUnavailable, "cannot reach Holdfast at %s: %v. Is the server running (holdfast serve, or docker compose up -d), and is that its address (HOLDFAST_URL)?", c.BaseURL, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return engine.Errorf(engine.CodeUnavailable, "the response from %s could not be read: %v", c.BaseURL, err)
	}
	if resp.StatusCode >= 300 {
		var envelope struct {
			Error *engine.Error `json:"error"`
		}
		if json.Unmarshal(data, &envelope) == nil && envelope.Error != nil && envelope.Error.Code != "" {
			return envelope.Error
		}
		// Not Holdfast's own error: a proxy, a wrong address, a crash.
		code := engine.CodeInternal
		if resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout {
			code = engine.CodeUnavailable
		}
		return engine.Errorf(code, "%s answered %s: %s", target, resp.Status, snippet(data))
	}
	if result == nil {
		return nil
	}
	if err := json.Unmarshal(data, result); err != nil {
		return engine.Errorf(engine.CodeInternal, "the response to %s could not be decoded (is %s a Holdfast server?): %v", operation, c.BaseURL, err)
	}
	return nil
}

func snippet(data []byte) string {
	s := strings.Join(strings.Fields(string(data)), " ")
	if len(s) > 200 {
		s = strings.ToValidUTF8(s[:200], "") + "..."
	}
	if s == "" {
		return "(empty body)"
	}
	return s
}

// Healthy reports whether the server answers its liveness probe.
func (c *Client) Healthy(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(c.BaseURL, "/")+"/healthz", nil)
	if err != nil {
		return err
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = defaultHTTP
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s/healthz answered %s", strings.TrimRight(c.BaseURL, "/"), resp.Status)
	}
	return nil
}

// --- typed conveniences -----------------------------------------------------
//
// Each is a thin wrapper over Call. Operations without a wrapper here (time
// travel with as_of, entity management, namespace administration, the change
// log) are called through Call directly.

// Context loads what is relevant to a task in one call: matching memories,
// recent events and current state. Call it when a task starts.
func (c *Client) Context(ctx context.Context, q engine.ContextQuery) (*engine.Context, error) {
	return call[engine.Context](ctx, c, "context_get", q)
}

// AddMemory stores a piece of text for later recall.
func (c *Client) AddMemory(ctx context.Context, in engine.MemoryInput) (*engine.Memory, error) {
	var out struct {
		Memory engine.Memory `json:"memory"`
	}
	if err := c.Call(ctx, "memory_add", in, &out); err != nil {
		return nil, err
	}
	return &out.Memory, nil
}

// SearchMemories finds memories by meaning and keywords.
func (c *Client) SearchMemories(ctx context.Context, q engine.MemoryQuery) (*engine.MemorySearchResult, error) {
	return call[engine.MemorySearchResult](ctx, c, "memory_search", q)
}

// UpdateMemory changes the fields of a memory that the patch sets.
func (c *Client) UpdateMemory(ctx context.Context, p engine.MemoryPatch) (*engine.Memory, error) {
	var out struct {
		Memory engine.Memory `json:"memory"`
	}
	if err := c.Call(ctx, "memory_update", p, &out); err != nil {
		return nil, err
	}
	return &out.Memory, nil
}

// DeleteMemory deletes a memory and reports whether it existed.
func (c *Client) DeleteMemory(ctx context.Context, id string) (bool, error) {
	var out struct {
		Deleted bool `json:"deleted"`
	}
	err := c.Call(ctx, "memory_delete", map[string]any{"id": id}, &out)
	return out.Deleted, err
}

// PutState creates or replaces the JSON document under a key. Set IfVersion
// for a compare-and-swap write.
func (c *Client) PutState(ctx context.Context, p engine.StatePut) (*engine.StateDoc, error) {
	var out struct {
		Document engine.StateDoc `json:"document"`
	}
	if err := c.Call(ctx, "state_put", p, &out); err != nil {
		return nil, err
	}
	return &out.Document, nil
}

// GetState reads the document under a key. An empty collection means the
// default one. A missing key fails with engine.CodeNotFound.
func (c *Client) GetState(ctx context.Context, collection, key string) (*engine.StateDoc, error) {
	args := map[string]any{"key": key}
	if collection != "" {
		args["collection"] = collection
	}
	var out struct {
		Document engine.StateDoc `json:"document"`
	}
	if err := c.Call(ctx, "state_get", args, &out); err != nil {
		return nil, err
	}
	return &out.Document, nil
}

// ListState lists the documents of a collection in key order.
func (c *Client) ListState(ctx context.Context, q engine.StateQuery) (*engine.StatePage, error) {
	return call[engine.StatePage](ctx, c, "state_list", q)
}

// DeleteState deletes the document under a key and reports whether it existed.
func (c *Client) DeleteState(ctx context.Context, collection, key string) (bool, error) {
	args := map[string]any{"key": key}
	if collection != "" {
		args["collection"] = collection
	}
	var out struct {
		Deleted bool `json:"deleted"`
	}
	err := c.Call(ctx, "state_delete", args, &out)
	return out.Deleted, err
}

// AppendEvent records an event on the timeline.
func (c *Client) AppendEvent(ctx context.Context, in engine.EventInput) (*engine.Event, error) {
	var out struct {
		Event engine.Event `json:"event"`
	}
	if err := c.Call(ctx, "event_append", in, &out); err != nil {
		return nil, err
	}
	return &out.Event, nil
}

// ListEvents reads the timeline, newest first by default.
func (c *Client) ListEvents(ctx context.Context, q engine.EventQuery) (*engine.EventPage, error) {
	return call[engine.EventPage](ctx, c, "event_list", q)
}

// ResolveEntity returns the canonical entity for a name, creating it unless
// the request says otherwise.
func (c *Client) ResolveEntity(ctx context.Context, r engine.EntityResolve) (*engine.EntityResolution, error) {
	return call[engine.EntityResolution](ctx, c, "entity_resolve", r)
}

// call runs an operation whose response is the result type itself.
func call[T any](ctx context.Context, c *Client, operation string, args any) (*T, error) {
	out := new(T)
	if err := c.Call(ctx, operation, args, out); err != nil {
		return nil, err
	}
	return out, nil
}
