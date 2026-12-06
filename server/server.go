// Package server serves Holdfast over HTTP.
//
//	POST /v1/<operation>    run an operation; body and response are JSON objects
//	                        (?namespace=<name> sets the namespace for a request
//	                        whose body names none)
//	GET  /v1/operations     every operation with its JSON Schemas
//	GET  /v1/openapi.json   the same as an OpenAPI 3.1 document
//	POST /mcp               Model Context Protocol (Streamable HTTP)
//	GET  /healthz, /readyz  liveness and readiness
//	GET  /metrics           Prometheus metrics
//
// The server holds no state of its own: it authenticates the caller, hands
// the request to an api.Service, and encodes the answer. That is what lets
// any number of these run in front of an engine, or a router stand in front
// of many.
package server

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ravistakumar/holdfast/api"
	"github.com/ravistakumar/holdfast/engine"
	"github.com/ravistakumar/holdfast/internal/jsonx"
)

// Authenticator establishes who is making a request. Returning an error
// rejects the request as unauthenticated.
//
// The open-source server ships two: none (every caller is anonymous) and
// static API keys. This is the seam for SSO: an OIDC or SAML authenticator
// validates a token here and returns a Principal carrying the user's groups,
// for an api.Authorizer to decide on.
type Authenticator interface {
	Authenticate(r *http.Request) (api.Principal, error)
}

// StaticKeys authenticates requests bearing one of a fixed set of API keys,
// sent as "Authorization: Bearer <key>".
type StaticKeys struct {
	keys []staticKey
}

type staticKey struct {
	name   string
	digest [sha256.Size]byte
}

// keyName is what a key's name may look like. Names are logged and recorded
// as the author of writes.
var keyName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// ParseKeys builds a StaticKeys from a comma-separated list of keys, each
// optionally named: "s3cret" or "ci:s3cret,laptop:0ther". The name identifies
// the key in logs and as the actor of its writes; the secret never appears
// anywhere.
//
// An empty list returns a nil Authenticator, which Options treats as "every
// caller is anonymous". The result is the interface rather than *StaticKeys so
// that this nil is a real nil: a nil pointer stored in an interface is not.
func ParseKeys(spec string) (Authenticator, error) {
	var keys []staticKey
	for _, item := range strings.Split(spec, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		name, secret, named := strings.Cut(item, ":")
		if !named {
			name, secret = "default", item
		}
		if name == "" || len(secret) < 8 {
			return nil, errors.New("each API key needs at least 8 characters, optionally prefixed with a name and a colon")
		}
		if !keyName.MatchString(name) {
			// Most likely a key with a colon in it. Splitting it would log
			// its first part as the name and check only the rest.
			return nil, errors.New("an API key's name may use only letters, digits, '.', '_' and '-' (at most 64); a key that contains a colon must be given a name: name:key")
		}
		keys = append(keys, staticKey{name: name, digest: sha256.Sum256([]byte(secret))})
	}
	if len(keys) == 0 {
		return nil, nil
	}
	return &StaticKeys{keys: keys}, nil
}

// Authenticate implements Authenticator.
func (k *StaticKeys) Authenticate(r *http.Request) (api.Principal, error) {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") || token == "" {
		return api.Principal{}, errors.New("send your API key as \"Authorization: Bearer <key>\"")
	}
	// Compare digests, and compare against every key, so that the time
	// taken says nothing about which key or how much of it matched.
	digest := sha256.Sum256([]byte(strings.TrimSpace(token)))
	name := ""
	for _, key := range k.keys {
		if subtle.ConstantTimeCompare(digest[:], key.digest[:]) == 1 {
			name = key.name
		}
	}
	if name == "" {
		return api.Principal{}, errors.New("the API key is not valid")
	}
	return api.Principal{ID: "key:" + name}, nil
}

// Options configures a Server.
type Options struct {
	Service *api.Service
	// Authenticator identifies callers. Nil makes every caller anonymous,
	// which is right for a server only reachable from the local machine.
	Authenticator Authenticator
	// MCP serves the /mcp endpoint. Nil disables it.
	MCP http.Handler
	// Metrics is served at /metrics. Nil disables the endpoint. To have it
	// count operations, also register it in api.Options.Meters.
	Metrics *Metrics
	// AllowedOrigins lists the web origins (for example
	// "http://localhost:6274") whose pages may call this server from a
	// browser. Requests from any other web page are refused. Programs that
	// are not browsers send no Origin and are unaffected.
	AllowedOrigins []string
	// MaxBodyBytes bounds a request body. Zero means 8 MiB.
	MaxBodyBytes int64
	Version      string
	Logger       *slog.Logger
	// Middleware wraps the whole handler, outermost first. This is where a
	// deployment adds rate limiting, tracing or request logging of its own.
	Middleware []func(http.Handler) http.Handler
}

// Server is the HTTP front end.
type Server struct {
	opts    Options
	log     *slog.Logger
	origins map[string]bool
	handler http.Handler
}

// New builds a Server.
func New(opts Options) *Server {
	if opts.MaxBodyBytes <= 0 {
		opts.MaxBodyBytes = 8 << 20
	}
	s := &Server{opts: opts, log: opts.Logger, origins: make(map[string]bool)}
	if s.log == nil {
		s.log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	for _, o := range opts.AllowedOrigins {
		if o = strings.TrimRight(strings.TrimSpace(o), "/"); o != "" {
			s.origins[strings.ToLower(o)] = true
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("GET /{$}", s.index)
	mux.Handle("GET /v1/operations", s.authed(http.HandlerFunc(s.operations)))
	mux.Handle("GET /v1/openapi.json", s.authed(http.HandlerFunc(s.openapi)))
	mux.Handle("POST /v1/{operation}", s.authed(http.HandlerFunc(s.call)))
	if opts.Metrics != nil {
		mux.Handle("GET /metrics", s.authed(http.HandlerFunc(s.metrics)))
	}
	if opts.MCP != nil {
		mux.Handle("/mcp", s.authed(opts.MCP))
	}
	mux.HandleFunc("/", s.fallback)
	var h http.Handler = mux
	h = s.guardOrigin(h)
	h = s.logRequests(h)
	for i := len(opts.Middleware) - 1; i >= 0; i-- {
		h = opts.Middleware[i](h)
	}
	s.handler = h
	return s
}

// Handler returns the server's http.Handler.
func (s *Server) Handler() http.Handler { return s.handler }

// ServeHTTP implements http.Handler.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

// Envelope is the JSON body of every failed request.
type Envelope struct {
	Error *engine.Error `json:"error"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	body, err := jsonx.Marshal(v)
	if err != nil {
		status = http.StatusInternalServerError
		body, _ = jsonx.Marshal(Envelope{engine.Errorf(engine.CodeInternal, "the response could not be encoded: %v", err)})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	w.Write(append(body, '\n'))
}

// WriteError writes err as an error envelope with the matching status.
func WriteError(w http.ResponseWriter, err error) {
	e := engine.AsError(err)
	if e.Code == engine.CodeUnauthenticated {
		w.Header().Set("WWW-Authenticate", `Bearer realm="holdfast"`)
	}
	writeJSON(w, api.HTTPStatus(e.Code), Envelope{e})
}

// authed wraps a handler so that it runs only for authenticated callers,
// with the caller's identity in the request context.
func (s *Server) authed(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.opts.Authenticator != nil {
			p, err := s.opts.Authenticator.Authenticate(r)
			if err != nil {
				WriteError(w, engine.Errorf(engine.CodeUnauthenticated, "%v", err))
				return
			}
			r = r.WithContext(api.WithPrincipal(r.Context(), p))
		}
		next.ServeHTTP(w, r)
	})
}

// guardOrigin refuses requests made by web pages that have not been allowed.
//
// A server on localhost is reachable from every page open in the user's
// browser, and a page can make it act with no credentials at all, by a plain
// cross-site request or by DNS rebinding. Browsers attach an Origin header to
// such requests, so the rule is simple: a request that carries an Origin must
// carry an allowed one.
func (s *Server) guardOrigin(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		if !s.origins[strings.ToLower(strings.TrimRight(origin, "/"))] {
			WriteError(w, engine.Errorf(engine.CodePermissionDenied,
				"requests from web origin %q are not allowed; add it to HOLDFAST_ALLOWED_ORIGINS to permit them", origin))
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Add("Vary", "Origin")
		if r.Method == http.MethodOptions {
			h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, MCP-Protocol-Version, Mcp-Method, Mcp-Name")
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(status int) {
	w.status = status
	w.ResponseWriter.WriteHeader(status)
}

func (s *Server) logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r)
		level := slog.LevelDebug
		if sw.status >= 500 {
			level = slog.LevelError
		}
		s.log.Log(r.Context(), level, "request", "method", r.Method, "path", r.URL.Path, "status", sw.status, "duration", time.Since(start))
	})
}

func (s *Server) index(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"name":       "holdfast",
		"version":    s.opts.Version,
		"about":      "Durable memory and state for long-running AI agents.",
		"operations": "/v1/operations",
		"openapi":    "/v1/openapi.json",
		"mcp":        "/mcp",
		"call":       "POST /v1/<operation> with a JSON object body",
	})
}

func (s *Server) ready(w http.ResponseWriter, _ *http.Request) {
	if _, err := s.opts.Service.Engine().Namespaces(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// OperationInfo is the description of one operation as served at
// /v1/operations.
type OperationInfo struct {
	Name         string      `json:"name"`
	Title        string      `json:"title"`
	Group        string      `json:"group"`
	Summary      string      `json:"summary"`
	Description  string      `json:"description,omitempty"`
	ReadOnly     bool        `json:"read_only"`
	Destructive  bool        `json:"destructive"`
	Idempotent   bool        `json:"idempotent"`
	Admin        bool        `json:"admin"`
	Core         bool        `json:"core"`
	InputSchema  *api.Schema `json:"input_schema"`
	OutputSchema *api.Schema `json:"output_schema"`
}

// Describe lists a service's operations in the form served at
// /v1/operations.
func Describe(svc *api.Service) []OperationInfo {
	ops := svc.Operations()
	out := make([]OperationInfo, len(ops))
	for i, op := range ops {
		out[i] = OperationInfo{
			Name: op.Name, Title: op.Title, Group: op.Group, Summary: op.Summary, Description: op.Description,
			ReadOnly: op.ReadOnly, Destructive: op.Destructive, Idempotent: op.Idempotent, Admin: op.Admin, Core: op.Core,
			InputSchema: op.Input, OutputSchema: op.Output,
		}
	}
	return out
}

func (s *Server) operations(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"version":           s.opts.Version,
		"default_namespace": s.opts.Service.DefaultNamespace(),
		"operations":        Describe(s.opts.Service),
	})
}

func (s *Server) openapi(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, api.OpenAPI(s.opts.Service, s.opts.Version))
}

func (s *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	namespaces, _ := s.opts.Service.Engine().Namespaces()
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.opts.Metrics.Write(w, len(namespaces))
}

// fallback answers requests that match no route, in the same JSON envelope as
// every other failure, so a client never has to parse a plain-text error.
func (s *Server) fallback(w http.ResponseWriter, r *http.Request) {
	if op, ok := strings.CutPrefix(r.URL.Path, "/v1/"); ok && r.Method != http.MethodPost && s.opts.Service.Lookup(op) != nil {
		w.Header().Set("Allow", "POST")
		writeJSON(w, http.StatusMethodNotAllowed, Envelope{engine.Errorf(engine.CodeInvalidArgument,
			"operations are called with POST: send POST /v1/%s with a JSON object body", op)})
		return
	}
	WriteError(w, engine.Errorf(engine.CodeNotFound,
		"there is no endpoint %s %s; GET / lists what this server offers", r.Method, r.URL.Path))
}

// ReadBody reads a request body of at most max bytes.
func ReadBody(w http.ResponseWriter, r *http.Request, max int64) ([]byte, error) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, max))
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			return nil, engine.Errorf(engine.CodePayloadTooLarge, "the request body exceeds the limit of %d bytes", max)
		}
		return nil, engine.Errorf(engine.CodeInvalidArgument, "the request body could not be read: %v", err)
	}
	return body, nil
}

// call runs POST /v1/<operation>.
func (s *Server) call(w http.ResponseWriter, r *http.Request) {
	// The body is read as JSON whatever its Content-Type says, so that a
	// bare `curl -d` works. Cross-site requests are stopped by guardOrigin:
	// browsers send Origin with every POST, including form posts.
	body, err := ReadBody(w, r, s.opts.MaxBodyBytes)
	if err != nil {
		WriteError(w, err)
		return
	}
	ctx := r.Context()
	if ns := r.URL.Query().Get("namespace"); ns != "" {
		// A default for this request, as on /mcp: a namespace named in the
		// body still wins, and operations that span namespaces ignore it.
		if err := engine.ValidateNamespace(ns); err != nil {
			WriteError(w, err)
			return
		}
		ctx = api.WithDefaultNamespace(ctx, ns)
	}
	result, err := s.opts.Service.Call(ctx, r.PathValue("operation"), body)
	if err != nil {
		if errors.Is(r.Context().Err(), context.Canceled) {
			return // the client went away; there is no one to answer
		}
		WriteError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}
