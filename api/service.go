// Package api defines Holdfast's operations: one registry of named, typed,
// documented operations that every transport serves identically.
//
//	HTTP   POST /v1/<operation>   with a JSON object body
//	MCP    tool <operation>       with the same JSON object as arguments
//	CLI    holdfast <operation>   with the same fields as flags
//
// An operation's JSON Schemas are generated from the Go types that implement
// it, and the HTTP reference, the OpenAPI document and the MCP tool list are
// generated from the registry. There is one place to change an operation and
// no way for its documentation to fall out of step.
//
// The package is also where a deployment plugs in policy. Authorizer,
// AuditSink and Meter are interfaces with permissive defaults; a build that
// needs per-namespace permissions, audit trails or usage billing supplies its
// own implementations and leaves the engine untouched.
package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/ravistakumar/holdfast/engine"
)

// DefaultNamespace is the namespace used when a request names none and the
// service was not configured with another default.
const DefaultNamespace = "default"

// Principal identifies who is calling. Transports establish it (see
// server.Authenticator) and attach it to the request context.
type Principal struct {
	// ID is a stable identifier such as "key:ci" or "user:ada@example.com".
	// It is recorded as the actor of every change the principal makes.
	ID string `json:"id"`
	// Attributes carries whatever else an authenticator knows (groups,
	// tenant, token scopes) for an Authorizer to decide on.
	Attributes map[string]string `json:"attributes,omitempty"`
}

// Anonymous is the principal of an unauthenticated caller.
var Anonymous = Principal{ID: "anonymous"}

type principalKey struct{}
type defaultNamespaceKey struct{}

// WithPrincipal attaches the caller's identity to a context.
func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}

// PrincipalFrom returns the caller's identity, or Anonymous.
func PrincipalFrom(ctx context.Context) Principal {
	if p, ok := ctx.Value(principalKey{}).(Principal); ok {
		return p
	}
	return Anonymous
}

// WithDefaultNamespace sets the namespace used by calls on this context that
// do not name one. A transport uses it to pin a connection to a namespace.
func WithDefaultNamespace(ctx context.Context, namespace string) context.Context {
	return context.WithValue(ctx, defaultNamespaceKey{}, namespace)
}

// Action is what a principal is asking to do.
type Action struct {
	Operation string
	Namespace string // empty for operations that span namespaces
	ReadOnly  bool
	Admin     bool
}

// Authorizer decides whether a principal may perform an action. Returning an
// error denies it; return an *engine.Error with CodePermissionDenied to
// control the message.
//
// The default, AllowAll, permits every action. This is the seam for
// role-based access control and per-namespace grants.
type Authorizer interface {
	Authorize(ctx context.Context, p Principal, a Action) error
}

// AllowAll is the Authorizer that permits everything.
type AllowAll struct{}

// Authorize always returns nil.
func (AllowAll) Authorize(context.Context, Principal, Action) error { return nil }

// Call describes one completed operation, for auditing and metering.
type Call struct {
	Time         time.Time
	Principal    Principal
	Operation    string
	Namespace    string
	ReadOnly     bool
	Admin        bool
	Code         engine.Code // empty on success
	Duration     time.Duration
	RequestBytes int
}

// AuditSink receives every completed operation. This is the seam for a
// tamper-evident audit log or a SIEM export. (What changed in the data is
// already recorded, with its actor, in each namespace's log.)
type AuditSink interface {
	RecordAudit(ctx context.Context, c Call)
}

// Meter receives every completed operation for usage accounting. This is the
// seam for quotas and billing; the server's own Prometheus metrics are
// implemented as a Meter.
type Meter interface {
	RecordUsage(ctx context.Context, c Call)
}

// Options configures a Service. The zero value is a working, permissive
// configuration.
type Options struct {
	DefaultNamespace string // "default" if empty
	Authorizer       Authorizer
	Audit            AuditSink
	Meters           []Meter
}

// Service executes operations against an engine.
type Service struct {
	eng    *engine.Engine
	opts   Options
	ops    []*Operation
	byName map[string]*Operation
}

// New returns a Service for eng.
func New(eng *engine.Engine, opts Options) *Service {
	if opts.DefaultNamespace == "" {
		opts.DefaultNamespace = DefaultNamespace
	}
	if opts.Authorizer == nil {
		opts.Authorizer = AllowAll{}
	}
	s := &Service{eng: eng, opts: opts, ops: operations(), byName: make(map[string]*Operation)}
	for _, op := range s.ops {
		if _, dup := s.byName[op.Name]; dup {
			panic("api: duplicate operation " + op.Name)
		}
		s.byName[op.Name] = op
	}
	return s
}

// Engine returns the engine the service runs on.
func (s *Service) Engine() *engine.Engine { return s.eng }

// DefaultNamespace returns the namespace used when a request names none.
func (s *Service) DefaultNamespace() string { return s.opts.DefaultNamespace }

// Operations returns every operation, in documentation order.
func (s *Service) Operations() []*Operation { return s.ops }

// Lookup returns the named operation, or nil.
func (s *Service) Lookup(name string) *Operation { return s.byName[name] }

// Operation is one named, typed, documented thing the service can do.
type Operation struct {
	Name        string // noun_verb, for example memory_search
	Title       string // short human-readable name
	Summary     string // one sentence: what it does
	Description string // when and how to use it, written for an AI agent reading a tool list
	Group       string // memory, state, event, entity, context, namespace or log

	ReadOnly    bool // changes nothing
	Destructive bool // removes data in a way reads will no longer see
	Idempotent  bool // repeating the call with the same arguments changes nothing further
	Admin       bool // operator-level: hidden from agents unless asked for
	Core        bool // part of the small default toolset offered to agents

	Input  *Schema // JSON Schema of the arguments object
	Output *Schema // JSON Schema of the result object

	decode func(raw json.RawMessage) (any, error)
	run    func(ctx context.Context, s *Service, params any) (any, error)
}

// Doc returns the summary and description as one text, the form used for
// MCP tool descriptions and OpenAPI.
func (op *Operation) Doc() string {
	if op.Description == "" {
		return op.Summary
	}
	return op.Summary + " " + op.Description
}

// define builds an Operation from a typed handler. The argument and result
// schemas come from P and R.
func define[P, R any](spec Operation, fn func(ctx context.Context, s *Service, p *P) (*R, error)) *Operation {
	op := spec
	op.Input = SchemaOf(reflect.TypeOf((*P)(nil)).Elem(), true)
	op.Output = SchemaOf(reflect.TypeOf((*R)(nil)).Elem(), false)
	input := op.Input
	op.decode = func(raw json.RawMessage) (any, error) {
		p := new(P)
		if err := decodeArgs(raw, p, input); err != nil {
			return nil, err
		}
		return p, nil
	}
	op.run = func(ctx context.Context, s *Service, params any) (any, error) {
		return fn(ctx, s, params.(*P))
	}
	return &op
}

// namespaced is implemented by argument types that address one namespace.
type namespaced interface{ namespaceRef() *string }

// nsParam is embedded by the arguments of every operation that works within
// a namespace.
type nsParam struct {
	Namespace string `json:"namespace,omitempty" desc:"Namespace to work in: an isolated space, typically one per agent, user, project or tenant. Omit to use the default namespace."`
}

func (p *nsParam) namespaceRef() *string { return &p.Namespace }

// asOfParam is embedded by the arguments of read operations, all of which
// can answer for a past moment.
type asOfParam struct {
	AsOf    *time.Time `json:"as_of,omitempty" desc:"Time travel: answer as things were at this moment (RFC 3339, for example 2026-01-31T09:00:00Z) instead of now."`
	AsOfSeq *uint64    `json:"as_of_seq,omitempty" desc:"Time travel: answer as things were right after the write with this log sequence number."`
}

func (p *asOfParam) point() engine.AsOf { return engine.AsOf{Time: p.AsOf, Seq: p.AsOfSeq} }

// Call runs the named operation with a JSON object of arguments and returns
// its result, ready to be encoded as JSON. Errors are always *engine.Error.
func (s *Service) Call(ctx context.Context, name string, args json.RawMessage) (result any, err error) {
	start := time.Now()
	principal := PrincipalFrom(ctx)
	call := Call{Time: start, Principal: principal, Operation: name, RequestBytes: len(args)}
	defer func() {
		if r := recover(); r != nil {
			// A bug in one operation must not take the server down.
			result, err = nil, engine.Errorf(engine.CodeInternal, "internal error in %s: %v", name, r)
		}
		if err != nil {
			err = engine.AsError(err)
			call.Code = engine.CodeOf(err)
		}
		call.Duration = time.Since(start)
		for _, m := range s.opts.Meters {
			m.RecordUsage(ctx, call)
		}
		if s.opts.Audit != nil {
			s.opts.Audit.RecordAudit(ctx, call)
		}
	}()

	op := s.byName[name]
	if op == nil {
		return nil, s.unknownOperation(name)
	}
	call.ReadOnly, call.Admin = op.ReadOnly, op.Admin
	params, err := op.decode(args)
	if err != nil {
		return nil, err
	}
	if n, ok := params.(namespaced); ok {
		ref := n.namespaceRef()
		if *ref == "" {
			*ref = s.opts.DefaultNamespace
			if def, ok := ctx.Value(defaultNamespaceKey{}).(string); ok && def != "" {
				*ref = def
			}
		}
		if err := engine.ValidateNamespace(*ref); err != nil {
			return nil, err
		}
		call.Namespace = *ref
	}
	action := Action{Operation: op.Name, Namespace: call.Namespace, ReadOnly: op.ReadOnly, Admin: op.Admin}
	if err := s.opts.Authorizer.Authorize(ctx, principal, action); err != nil {
		var e *engine.Error
		if errors.As(err, &e) {
			return nil, e
		}
		return nil, engine.Errorf(engine.CodePermissionDenied, "%s is not allowed to run %s: %v", principal.ID, op.Name, err)
	}
	if principal.ID != "" && principal.ID != Anonymous.ID {
		ctx = engine.WithActor(ctx, principal.ID)
	}
	return op.run(ctx, s, params)
}

// unknownOperation builds an error that helps the caller find the operation
// they meant.
func (s *Service) unknownOperation(name string) *engine.Error {
	names := make([]string, len(s.ops))
	for i, op := range s.ops {
		names[i] = op.Name
	}
	e := engine.Errorf(engine.CodeUnknownOperation, "there is no operation %q", name)
	if near := closest(name, names); near != "" {
		e.Message += fmt.Sprintf("; did you mean %q?", near)
	}
	return e.With("operations", names)
}

// decodeArgs decodes a JSON object of arguments into dst, strictly: unknown
// fields and wrong types are errors, and the error says how to fix the call.
// A caller that misspells a field should hear about it, not have it ignored.
func decodeArgs(raw json.RawMessage, dst any, schema *Schema) error {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	var fields map[string]json.RawMessage
	if raw[0] != '{' || json.Unmarshal(raw, &fields) != nil {
		if raw[0] == '{' {
			return engine.Errorf(engine.CodeInvalidArgument, "arguments are not valid JSON")
		}
		return engine.Errorf(engine.CodeInvalidArgument, "arguments must be a JSON object, for example {\"query\": \"...\"}")
	}
	valid := make([]string, len(schema.Properties))
	for i, p := range schema.Properties {
		valid[i] = p.Name
	}
	unknown := make([]string, 0)
	for name := range fields {
		if schema.Property(name) == nil {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		e := engine.Errorf(engine.CodeInvalidArgument, "unknown field %q", unknown[0])
		// The suggestion ends its sentence with "?", so what follows must not
		// add a "." of its own.
		sep := ". "
		if near := closest(unknown[0], valid); near != "" {
			e.Message += fmt.Sprintf("; did you mean %q?", near)
			sep = " "
		}
		if len(valid) == 0 {
			e.Message += sep + "This operation takes no arguments."
		} else {
			e.Message += sep + "Valid fields: " + strings.Join(valid, ", ") + "."
		}
		return e.With("valid_fields", valid)
	}
	for _, name := range schema.Required {
		if v, ok := fields[name]; !ok || string(bytes.TrimSpace(v)) == "null" {
			return engine.Errorf(engine.CodeInvalidArgument, "%s is required", name).With("field", name)
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return describeDecodeError(err, schema)
	}
	return nil
}

func describeDecodeError(err error, schema *Schema) *engine.Error {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		field := jsonPath(typeErr.Field)
		want := "a different type"
		top, _, _ := strings.Cut(field, ".")
		if p := schema.Property(top); p != nil && top == field {
			want = p.TypeName()
		}
		return engine.Errorf(engine.CodeInvalidArgument, "field %q must be %s, but a JSON %s was given", field, want, typeErr.Value).
			With("field", field)
	}
	msg := strings.TrimPrefix(err.Error(), "json: ")
	if strings.Contains(msg, "parsing time") {
		return engine.Errorf(engine.CodeInvalidArgument, "timestamps must be RFC 3339, for example 2026-01-31T09:00:00Z (%s)", msg)
	}
	return engine.Errorf(engine.CodeInvalidArgument, "arguments could not be read: %s", msg)
}

// jsonPath turns json.UnmarshalTypeError.Field into the path a caller wrote.
// Some Go versions (1.24.0 among them) put the Go type's name in front of it,
// as in "MemoryQuery.limit"; Go type names start with a capital letter and
// this API's field names never do, so leading segments that do are dropped.
func jsonPath(field string) string {
	for {
		head, rest, ok := strings.Cut(field, ".")
		if !ok || head == "" || head[0] < 'A' || head[0] > 'Z' {
			return field
		}
		field = rest
	}
}

// closest returns the candidate most like name, if any is close enough to be
// a plausible typo.
func closest(name string, candidates []string) string {
	best, bestDist := "", len(name)/2+1
	for _, c := range candidates {
		if d := editDistance(name, c); d < bestDist {
			best, bestDist = c, d
		}
	}
	return best
}

// editDistance is the Levenshtein distance between two short strings.
func editDistance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			cost := 1
			if a[i-1] == b[j-1] {
				cost = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(b)]
}

// HTTPStatus maps an error code to the HTTP status it is served with.
// Clients should branch on the code, which is more specific than the status.
func HTTPStatus(code engine.Code) int {
	switch code {
	case engine.CodeInvalidArgument, engine.CodeFailedPrecondition:
		return 400
	case engine.CodeUnauthenticated:
		return 401
	case engine.CodePermissionDenied:
		return 403
	case engine.CodeNotFound, engine.CodeUnknownOperation:
		return 404
	case engine.CodeAlreadyExists, engine.CodeVersionConflict:
		return 409
	case engine.CodePayloadTooLarge:
		return 413
	case engine.CodeUnavailable:
		return 503
	}
	return 500
}

// ErrorCodes lists every error code with its meaning, for documentation.
var ErrorCodes = []struct {
	Code    engine.Code
	Meaning string
}{
	{engine.CodeInvalidArgument, "The request is malformed or a value is out of range. Fix the arguments; retrying unchanged will fail again."},
	{engine.CodeNotFound, "The record addressed by ID or key does not exist."},
	{engine.CodeAlreadyExists, "A record with that ID or name already exists."},
	{engine.CodeVersionConflict, "A compare-and-swap write lost a race: the document changed since it was read. Read it again and retry."},
	{engine.CodeFailedPrecondition, "The request is valid but the system is not in a state to serve it, for example vector search on a namespace whose embedder changed. The message says what to do."},
	{engine.CodeUnknownOperation, "No operation has that name."},
	{engine.CodePayloadTooLarge, "The request or one of its values exceeds a size limit."},
	{engine.CodeUnauthenticated, "Credentials are missing or wrong."},
	{engine.CodePermissionDenied, "The caller is not allowed to do this."},
	{engine.CodeUnavailable, "A temporary failure, such as an embedding service outage. Retry later."},
	{engine.CodeInternal, "A bug or unexpected condition in Holdfast."},
}
