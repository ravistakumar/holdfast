// Package mcp serves Holdfast's operations as Model Context Protocol tools.
//
// The server speaks two eras of the protocol at once, because clients in the
// field do:
//
//   - The revisions up to 2025-11-25 open with an initialize handshake and
//     then call tools/list and tools/call.
//   - Revision 2026-07-28 has no handshake and no sessions. Every request
//     names its protocol version in _meta, results carry resultType, and
//     server/discover replaces initialize.
//
// Each request is classified on its own: one that carries the modern _meta
// version (or, over HTTP, a modern MCP-Protocol-Version header) is served
// with modern shapes, anything else with the earlier ones. The server keeps
// no per-connection state in either era, so any instance can answer any
// request.
//
// It is written against the specification rather than an SDK: the surface
// Holdfast needs is small (tools only), and Holdfast has no dependencies.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/ravistakumar/holdfast/api"
	"github.com/ravistakumar/holdfast/engine"
	"github.com/ravistakumar/holdfast/internal/jsonx"
)

// Protocol revisions this server implements, newest first within each era.
var (
	ModernVersions = []string{"2026-07-28"}
	LegacyVersions = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}
)

// Keys of the _meta object defined by revision 2026-07-28.
const (
	metaVersion      = "io.modelcontextprotocol/protocolVersion"
	metaCapabilities = "io.modelcontextprotocol/clientCapabilities"
	metaServerInfo   = "io.modelcontextprotocol/serverInfo"
)

// JSON-RPC and MCP error codes.
const (
	codeParseError      = -32700
	codeInvalidRequest  = -32600
	codeMethodNotFound  = -32601
	codeInvalidParams   = -32602
	codeHeaderMismatch  = -32020
	codeUnsupportedVers = -32022
)

// Tool sets a client can be offered. Each contains the one before it.
const (
	ToolsCore  = "core"  // the small default set for agents
	ToolsAll   = "all"   // every operation except operator-level ones
	ToolsAdmin = "admin" // everything
)

// rank orders the tool sets from the smallest to the largest.
func rank(set string) int {
	switch set {
	case ToolsAll:
		return 1
	case ToolsAdmin:
		return 2
	}
	return 0
}

// Instructions is the guidance given to a model when it connects: what
// Holdfast is for and how to use it well.
const Instructions = `Holdfast is your durable memory and state. What you store here survives the end of this conversation; what you do not store is gone.

How to use it:
- Starting a task or conversation: call context_get with query set to what you are about to do. It returns relevant memories, recent events and current state in one call. Do this before answering from scratch.
- Learning something worth keeping (a fact, a preference, a decision and its reason, a lesson from a mistake): call memory_add with one self-contained statement, and link the entities it is about, for example {"type": "person", "name": "Ada"}.
- Finding out a memory is wrong or outdated: call memory_update or memory_delete. Do not add a second memory that contradicts the first.
- Tracking things that have a current value (plans, task lists, progress, settings): use state_put and state_get. When updating, pass the version you read as if_version; on version_conflict read again and retry.
- Keeping a trail of what happened (tool calls, actions, outcomes): use event_append. Events are what happened; memories are what to remember about it.

Good to know:
- Everything lives in a namespace. Leave namespace out unless you were told which one to use.
- Read tools accept as_of (a time) to see things as they were in the past.
- A failed call returns {"error": {"code", "message"}}. The message says how to fix the call.`

// Options configures a Server.
type Options struct {
	Service *api.Service
	Version string
	// Tools is the largest set of operations a connection is offered:
	// ToolsCore (the default), ToolsAll or ToolsAdmin. A connection gets
	// this set unless it asks for a smaller one; it can never get a larger
	// one, so this is where an operator decides what agents may be handed.
	Tools  string
	Logger *slog.Logger
	// MaxBodyBytes bounds one message. Zero means 8 MiB.
	MaxBodyBytes int64
}

// Server answers MCP requests by calling an api.Service.
type Server struct {
	opts Options
	log  *slog.Logger
}

// New returns an MCP server.
func New(opts Options) (*Server, error) {
	switch opts.Tools {
	case "":
		opts.Tools = ToolsCore
	case ToolsCore, ToolsAll, ToolsAdmin:
	default:
		return nil, fmt.Errorf("tool set %q is not valid; use core, all or admin", opts.Tools)
	}
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 8 << 20
	}
	log := opts.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Server{opts: opts, log: log}, nil
}

// offered reports whether an operation is in the given tool set.
func offered(op *api.Operation, set string) bool {
	switch set {
	case ToolsAdmin:
		return true
	case ToolsAll:
		return !op.Admin
	}
	return op.Core
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// envelope is the part of params that tells the eras apart.
type envelope struct {
	Meta map[string]json.RawMessage `json:"_meta"`
	Name string                     `json:"name"`
}

// conn is what the transport knows about where a message came from.
type conn struct {
	tools string
	// HTTP only: header values, for the checks the modern transport requires.
	http          bool
	headerVersion string
	headerMethod  string
	headerName    string
}

// reply is the outcome of handling one message.
type reply struct {
	body   []byte // nil when the message needs no answer (a notification)
	status int    // HTTP status to use
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}

// handle processes one JSON-RPC message.
func (s *Server) handle(ctx context.Context, msg []byte, c conn) reply {
	fail := func(id json.RawMessage, status, code int, message string, data any) reply {
		if id == nil {
			id = json.RawMessage("null")
		}
		body, _ := jsonx.Marshal(rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{code, message, data}})
		return reply{body, status}
	}
	msg = bytes.TrimSpace(msg)
	if len(msg) > 0 && msg[0] == '[' {
		return fail(nil, http.StatusBadRequest, codeInvalidRequest, "JSON-RPC batches are not supported; send one message per request", nil)
	}
	var req rpcRequest
	if err := json.Unmarshal(msg, &req); err != nil {
		return fail(nil, http.StatusBadRequest, codeParseError, "Parse error: the message is not valid JSON", nil)
	}
	if req.Method == "" {
		if req.JSONRPC == "2.0" && req.ID != nil {
			return reply{nil, http.StatusAccepted} // a response from the client; nothing to do
		}
		return fail(req.ID, http.StatusBadRequest, codeInvalidRequest, "Invalid request: no method", nil)
	}
	if req.ID == nil {
		// A notification (notifications/initialized, notifications/cancelled,
		// ...). The server is stateless, so there is nothing to record.
		return reply{nil, http.StatusAccepted}
	}

	var env envelope
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &env); err != nil {
			return fail(req.ID, http.StatusBadRequest, codeInvalidParams, "Invalid params: expected a JSON object", nil)
		}
	}
	var bodyVersion string
	if raw, ok := env.Meta[metaVersion]; ok {
		json.Unmarshal(raw, &bodyVersion)
	}
	modern := req.Method != "initialize" &&
		(bodyVersion != "" || contains(ModernVersions, c.headerVersion) || req.Method == "server/discover")

	if modern {
		unsupported := func(requested string) reply {
			return fail(req.ID, http.StatusBadRequest, codeUnsupportedVers, "Unsupported protocol version",
				map[string]any{"supported": ModernVersions, "requested": requested})
		}
		mismatch := func(format string, args ...any) reply {
			return fail(req.ID, http.StatusBadRequest, codeHeaderMismatch, "Header mismatch: "+fmt.Sprintf(format, args...), nil)
		}
		// server/discover is how a client finds out what we speak, so it is
		// answered even when the client has not committed to a version.
		probing := req.Method == "server/discover" && bodyVersion == "" && c.headerVersion == ""
		if !probing {
			if bodyVersion == "" {
				return fail(req.ID, http.StatusBadRequest, codeInvalidParams,
					"Invalid params: _meta[\""+metaVersion+"\"] is required", nil)
			}
			if !contains(ModernVersions, bodyVersion) {
				return unsupported(bodyVersion)
			}
			if c.http {
				switch {
				case c.headerVersion == "":
					return mismatch("the MCP-Protocol-Version header is required")
				case c.headerVersion != bodyVersion:
					return mismatch("MCP-Protocol-Version is %q but the request body says %q", c.headerVersion, bodyVersion)
				case c.headerMethod == "":
					return mismatch("the Mcp-Method header is required")
				case c.headerMethod != req.Method:
					return mismatch("Mcp-Method is %q but the request body says %q", c.headerMethod, req.Method)
				}
				if req.Method == "tools/call" {
					switch name := decodeHeaderValue(c.headerName); {
					case c.headerName == "":
						return mismatch("the Mcp-Name header is required for tools/call")
					case name != env.Name:
						return mismatch("Mcp-Name is %q but the request body says %q", name, env.Name)
					}
				}
			}
			if _, ok := env.Meta[metaCapabilities]; !ok {
				return fail(req.ID, http.StatusBadRequest, codeInvalidParams,
					"Invalid params: _meta[\""+metaCapabilities+"\"] is required", nil)
			}
		}
	} else if c.http && c.headerVersion != "" && !contains(LegacyVersions, c.headerVersion) {
		return fail(req.ID, http.StatusBadRequest, codeInvalidRequest,
			fmt.Sprintf("Unsupported MCP-Protocol-Version %q", c.headerVersion),
			map[string]any{"supported": append(append([]string{}, ModernVersions...), LegacyVersions...)})
	}

	serverInfo := map[string]any{"name": "holdfast", "title": "Holdfast", "version": s.opts.Version}
	// finish adds what every modern result carries.
	finish := func(result map[string]any) map[string]any {
		if modern {
			result["resultType"] = "complete"
			result["_meta"] = map[string]any{metaServerInfo: serverInfo}
		}
		return result
	}
	ok := func(result map[string]any) reply {
		body, err := jsonx.Marshal(rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: finish(result)})
		if err != nil {
			return fail(req.ID, http.StatusInternalServerError, -32603, "Internal error: the result could not be encoded", nil)
		}
		return reply{body, http.StatusOK}
	}

	switch req.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(req.Params, &p)
		version := LegacyVersions[0]
		if contains(LegacyVersions, p.ProtocolVersion) {
			version = p.ProtocolVersion
		}
		return ok(map[string]any{
			"protocolVersion": version,
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      serverInfo,
			"instructions":    Instructions,
		})

	case "server/discover":
		return ok(map[string]any{
			"supportedVersions": ModernVersions,
			"capabilities":      map[string]any{"tools": map[string]any{}},
			"instructions":      Instructions,
			"ttlMs":             3600_000,
			"cacheScope":        "public",
		})

	case "ping":
		return ok(map[string]any{})

	case "tools/list":
		tools := []any{}
		for _, op := range s.opts.Service.Operations() {
			if offered(op, c.tools) {
				tools = append(tools, toolOf(op))
			}
		}
		result := map[string]any{"tools": tools}
		if modern {
			// The list only changes when the server is upgraded or reconfigured.
			result["ttlMs"] = 300_000
			result["cacheScope"] = "public"
		}
		return ok(result)

	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
			return fail(req.ID, http.StatusOK, codeInvalidParams, "Invalid params: tools/call needs a tool name", nil)
		}
		op := s.opts.Service.Lookup(p.Name)
		if op == nil || !offered(op, c.tools) {
			return fail(req.ID, http.StatusOK, codeInvalidParams, "Unknown tool: "+p.Name, nil)
		}
		// A tool that fails is still a successful protocol exchange: the
		// error goes in the result, where the model can read it and adjust.
		var text []byte
		result, err := s.opts.Service.Call(ctx, p.Name, p.Arguments)
		isError := err != nil
		if isError {
			text, _ = jsonx.Marshal(map[string]any{"error": engine.AsError(err)})
		} else if text, err = jsonx.Marshal(result); err != nil {
			text, _ = jsonx.Marshal(map[string]any{"error": engine.Errorf(engine.CodeInternal, "the result could not be encoded: %v", err)})
			isError = true
		}
		return ok(map[string]any{
			"content": []any{map[string]any{"type": "text", "text": string(text)}},
			"isError": isError,
		})
	}
	status := http.StatusOK
	if modern {
		status = http.StatusNotFound
	}
	return fail(req.ID, status, codeMethodNotFound, "Method not found: "+req.Method, nil)
}

// toolOf describes an operation as an MCP tool.
func toolOf(op *api.Operation) map[string]any {
	return map[string]any{
		"name":        op.Name,
		"title":       op.Title,
		"description": op.Doc(),
		"inputSchema": op.Input,
		"annotations": map[string]any{
			"title":           op.Title,
			"readOnlyHint":    op.ReadOnly,
			"destructiveHint": op.Destructive,
			"idempotentHint":  op.Idempotent,
			"openWorldHint":   false, // tools only touch Holdfast's own data
		},
	}
}

// decodeHeaderValue undoes the encoding the protocol uses for header values
// that are not plain ASCII: =?base64?<data>?=
func decodeHeaderValue(v string) string {
	if rest, ok := strings.CutPrefix(v, "=?base64?"); ok {
		if data, ok := strings.CutSuffix(rest, "?="); ok {
			if raw, err := base64.StdEncoding.DecodeString(data); err == nil {
				return string(raw)
			}
		}
	}
	return v
}

// ServeHTTP implements the Streamable HTTP transport: one JSON-RPC message
// per POST, answered with one JSON response. The server never initiates
// messages, so there is no event stream to open.
//
// Two query parameters tailor a connection: ?namespace=<name> makes that
// namespace the default for its tool calls, and ?tools=core|all|admin
// narrows the tool set. Asking for more than Options.Tools is refused rather
// than quietly reduced, so a client never works with fewer tools than its
// configuration says it has.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "this endpoint accepts POST only", http.StatusMethodNotAllowed)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, s.opts.MaxBodyBytes))
	if err != nil {
		http.Error(w, "the request body is too large or could not be read", http.StatusRequestEntityTooLarge)
		return
	}
	c := conn{
		tools:         s.opts.Tools,
		http:          true,
		headerVersion: r.Header.Get("MCP-Protocol-Version"),
		headerMethod:  r.Header.Get("Mcp-Method"),
		headerName:    r.Header.Get("Mcp-Name"),
	}
	ctx := r.Context()
	q := r.URL.Query()
	if ns := q.Get("namespace"); ns != "" {
		if err := engine.ValidateNamespace(ns); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ctx = api.WithDefaultNamespace(ctx, ns)
	}
	if set := q.Get("tools"); set != "" {
		if set != ToolsCore && set != ToolsAll && set != ToolsAdmin {
			http.Error(w, "tools must be core, all or admin", http.StatusBadRequest)
			return
		}
		if rank(set) > rank(s.opts.Tools) {
			http.Error(w, fmt.Sprintf("this server offers at most the %q tool set over MCP, so ?tools=%s is refused; "+
				"whoever runs the server can raise that with HOLDFAST_MCP_TOOLS=%s", s.opts.Tools, set, set), http.StatusForbidden)
			return
		}
		c.tools = set
	}
	rep := s.handle(ctx, body, c)
	if rep.body == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(rep.status)
	w.Write(rep.body)
}

// maxLine bounds one stdio message.
const maxLine = 32 << 20

// ServeStdio implements the stdio transport: newline-delimited JSON-RPC
// messages on in, responses on out. It returns when in is closed. Nothing
// but protocol messages may be written to out; diagnostics belong on stderr.
func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	return serveLines(ctx, in, out, func(ctx context.Context, line []byte) []byte {
		return s.handle(ctx, line, conn{tools: s.opts.Tools}).body
	})
}

// serveLines runs a newline-delimited request/response loop.
func serveLines(ctx context.Context, in io.Reader, out io.Writer, handle func(context.Context, []byte) []byte) error {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64<<10), maxLine)
	w := bufio.NewWriter(out)
	for sc.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		if resp := handle(ctx, line); resp != nil {
			w.Write(resp)
			w.WriteByte('\n')
			if err := w.Flush(); err != nil {
				return err
			}
		}
	}
	if err := sc.Err(); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}
