package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// Relay connects an MCP client that speaks stdio to a Holdfast server's /mcp
// endpoint. It is what `holdfast mcp --url` runs: the client launches a small
// local process, and that process forwards each message to the server, so
// several agents and tools can share one running Holdfast.
//
// The relay understands just enough of each message to set the HTTP headers
// the protocol requires. Everything else passes through untouched, which
// keeps it correct for protocol features it has never heard of.
type Relay struct {
	URL    string // the server's MCP endpoint, for example http://localhost:4653/mcp
	APIKey string // sent as a bearer token when non-empty
	Client *http.Client
}

// Serve forwards messages from in to the server and writes answers to out,
// until in is closed.
func (r *Relay) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	client := r.Client
	if client == nil {
		client = http.DefaultClient
	}
	shown := redact(r.URL)
	return serveLines(ctx, in, out, func(ctx context.Context, line []byte) []byte {
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params envelope        `json:"params"`
		}
		json.Unmarshal(line, &msg) // best effort: an unreadable message is the server's to reject

		fail := func(format string, args ...any) []byte {
			if msg.ID == nil {
				return nil // a notification gets no answer, not even a failure
			}
			body, _ := json.Marshal(rpcResponse{JSONRPC: "2.0", ID: msg.ID,
				Error: &rpcError{Code: -32603, Message: fmt.Sprintf(format, args...)}})
			return body
		}

		req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, bytes.NewReader(line))
		if err != nil {
			return fail("the Holdfast URL %q is not valid", shown)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if r.APIKey != "" {
			req.Header.Set("Authorization", "Bearer "+r.APIKey)
		}
		var version string
		if raw, ok := msg.Params.Meta[metaVersion]; ok {
			json.Unmarshal(raw, &version)
		}
		if version != "" {
			req.Header.Set("MCP-Protocol-Version", version)
			req.Header.Set("Mcp-Method", msg.Method)
			if msg.Method == "tools/call" {
				req.Header.Set("Mcp-Name", encodeHeaderValue(msg.Params.Name))
			}
		}
		resp, err := client.Do(req)
		if err != nil {
			return fail("cannot reach the Holdfast server at %s: %v. Is it running?", shown, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, maxLine))
		if err != nil {
			return fail("the answer from the Holdfast server could not be read: %v", err)
		}
		body = bytes.TrimSpace(body)
		if len(body) == 0 {
			return nil
		}
		var compact bytes.Buffer
		if json.Compact(&compact, body) != nil {
			// Not JSON: an authentication failure, a proxy's error page.
			return fail("the Holdfast server at %s answered %s: %s", shown, resp.Status, truncate(string(body), 300))
		}
		if !bytes.Contains(compact.Bytes(), []byte(`"jsonrpc"`)) {
			// JSON, but not a protocol message: the HTTP layer's own error.
			return fail("the Holdfast server at %s answered %s: %s", shown, resp.Status, truncate(compact.String(), 300))
		}
		return compact.Bytes()
	})
}

// redact returns the URL to show in messages, which reach a model: without
// a password, if it has one.
func redact(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "(unparseable)"
	}
	return u.Redacted()
}

// encodeHeaderValue makes a value safe to send in an HTTP header, using the
// protocol's base64 form when it is not printable ASCII.
func encodeHeaderValue(v string) string {
	for i := 0; i < len(v); i++ {
		if v[i] < 0x20 || v[i] > 0x7e {
			return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(v)) + "?="
		}
	}
	return v
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "..."
}
