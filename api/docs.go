package api

import (
	"fmt"
	"sort"
	"strings"
)

// Groups lists the operation groups in documentation order, with a line on
// what each is for.
var Groups = []struct{ Name, About string }{
	{"context", "One call that assembles what an agent needs to start work."},
	{"memory", "Text an agent wants to recall later, searchable by meaning and by keyword."},
	{"state", "Versioned JSON documents read and written by key, with compare-and-swap."},
	{"event", "The append-only timeline of what happened: messages, tool calls, actions."},
	{"entity", "Canonical people, projects and things that memories and events refer to."},
	{"namespace", "Isolated spaces, one per agent, user, project or tenant."},
	{"log", "The ordered record of every change: audit trail and change feed, and the purge that removes values from it for good."},
}

// Markdown renders the operation reference as a Markdown document. It is the
// source of docs/api.md; a test fails if the two differ.
func Markdown(s *Service) string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	w("# API reference\n\n")
	w("<!-- Generated from the operation registry by `holdfast ops --markdown`. Do not edit by hand: run `make docs`. -->\n\n")
	w("Holdfast has one API with three ways in. Every operation below is\n\n")
	w("- an HTTP endpoint: `POST /v1/<operation>` with a JSON object as the body,\n")
	w("- an MCP tool named `<operation>` taking the same JSON object as arguments,\n")
	w("- a CLI command: `holdfast <operation> --field value ...`.\n\n")
	w("Arguments and results are the same JSON in all three. The machine-readable form of this page is served at\n")
	w("`GET /v1/operations` (JSON Schemas) and `GET /v1/openapi.json` (OpenAPI 3.1).\n\n")

	w("## Conventions\n\n")
	w("**Namespaces.** Almost every operation takes an optional `namespace`: an isolated space, typically one per agent, user,\n")
	w("project or tenant. Omit it to use the default namespace (`%s` unless configured otherwise). Names are 1-128 characters\n", s.DefaultNamespace())
	w("from `a-z`, `0-9`, `.`, `_` and `-`, starting with a letter or digit and not ending with a dot. A namespace comes into\n")
	w("existence with its first successful write; reading one that has never been written returns empty results, not an error.\n\n")
	w("**Time travel.** Every operation that reads a namespace's data takes `as_of` (an RFC 3339 time) or `as_of_seq` (a log\n")
	w("sequence number) and then answers as the namespace was at that point, however much is written while it runs. Every\n")
	w("record carries the `seq` of the write that produced it. (`namespace_list` and `log_read` take neither: one is not about\n")
	w("a single namespace, the other is the history itself.)\n\n")
	w("**Strict arguments.** Unknown fields and wrong types are rejected with an error that lists the valid fields. Limits are\n")
	w("clamped to their documented maximum rather than rejected.\n\n")
	w("**Results.** Every answer is a JSON object. A single record sits under a key named for what it is (`memory`,\n")
	w("`document`, `event`, `entity`) and a list under the plural, so `state_get` answers `{\"document\": {...}}` and\n")
	w("`memory_search` answers `{\"memories\": [...]}`. Each operation's table below lists its fields.\n\n")
	w("**Paging.** List operations return `next_cursor` when there is more. Pass it back as `cursor`, unchanged, with the same\n")
	w("other arguments.\n\n")
	w("**Filters.** `filter` arguments use a small MongoDB-style language: `{\"field\": value}` for equality, dotted paths for\n")
	w("nested fields, and the operators `$eq $ne $gt $gte $lt $lte $in $nin $exists $and $or $not`,\n")
	w("for example `{\"status\": \"open\", \"priority\": {\"$gte\": 2}}`.\n\n")
	w("**Errors.** A failed call returns `{\"error\": {\"code\", \"message\", \"details\"}}`. Branch on `code`; show `message` to a\n")
	w("human or a model. Over MCP the same object is the tool result, with `isError` set.\n\n")
	w("| Code | HTTP status | Meaning |\n|---|---|---|\n")
	for _, c := range ErrorCodes {
		w("| `%s` | %d | %s |\n", c.Code, HTTPStatus(c.Code), cell(c.Meaning))
	}
	w("\n")

	w("## Operations\n\n")
	w("Operations marked *core* are the tools offered to agents over MCP by default. The others are offered when the server\n")
	w("is run with `HOLDFAST_MCP_TOOLS=all`, and those marked *admin*, which are operator-level, only with\n")
	w("`HOLDFAST_MCP_TOOLS=admin`. That setting is a ceiling: a connection can narrow it with `?tools=`, not widen it.\n")
	w("Over HTTP and the CLI every operation is available.\n\n")
	for _, g := range Groups {
		w("**%s** — %s\n\n", strings.ToUpper(g.Name[:1])+g.Name[1:], g.About)
		w("| Operation | What it does |\n|---|---|\n")
		for _, op := range s.Operations() {
			if op.Group == g.Name {
				w("| [`%s`](#%s)%s | %s |\n", op.Name, op.Name, marks(op), cell(op.Summary))
			}
		}
		w("\n")
	}

	types := map[string]*Schema{}
	for _, op := range s.Operations() {
		w("### %s\n\n", op.Name)
		w("%s%s\n\n", op.Summary, markLine(op))
		if op.Description != "" {
			w("%s\n\n", op.Description)
		}
		if len(op.Input.Properties) == 0 {
			w("Takes no arguments.\n\n")
		} else {
			w("| Argument | Type | Required | Description |\n|---|---|---|---|\n")
			required := map[string]bool{}
			for _, name := range op.Input.Required {
				required[name] = true
			}
			for _, p := range op.Input.Properties {
				req := ""
				if required[p.Name] {
					req = "yes"
				}
				w("| `%s` | %s | %s | %s |\n", p.Name, cell(typeRef(p.Schema, types)), req, cell(describe(p.Schema)))
			}
			w("\n")
		}
		w("Returns:\n\n| Field | Type | Description |\n|---|---|---|\n")
		for _, p := range op.Output.Properties {
			w("| `%s` | %s | %s |\n", p.Name, cell(typeRef(p.Schema, types)), cell(describe(p.Schema)))
		}
		w("\n")
	}

	w("## Record types\n\n")
	names := make([]string, 0, len(types))
	for name := range types {
		names = append(names, name)
	}
	// Rendering a type can reveal further types, so iterate until none are new.
	rendered := map[string]bool{}
	for len(names) > 0 {
		sort.Strings(names)
		next := map[string]*Schema{}
		for _, name := range names {
			rendered[name] = true
			w("### %s\n\n| Field | Type | Description |\n|---|---|---|\n", name)
			for _, p := range types[name].Properties {
				w("| `%s` | %s | %s |\n", p.Name, cell(typeRef(p.Schema, next)), cell(describe(p.Schema)))
			}
			w("\n")
		}
		names = names[:0]
		for name, sch := range next {
			if !rendered[name] {
				if _, known := types[name]; !known {
					types[name] = sch
					names = append(names, name)
				}
			}
		}
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// typeRef names a schema's type, linking shared record types and remembering
// them in seen so they get their own section.
func typeRef(s *Schema, seen map[string]*Schema) string {
	switch {
	case s.Type == "array":
		return "array of " + typeRef(s.Items, seen)
	case s.Type == "object" && s.Name != "" && len(s.Properties) > 0:
		seen[s.Name] = s
		return fmt.Sprintf("[%s](#%s)", s.Name, strings.ToLower(s.Name))
	case s.Type == "object" && s.Values != nil:
		return "object of " + typeRef(s.Values, seen)
	}
	return s.TypeName()
}

// describe is a property's description with its default and bounds appended.
func describe(s *Schema) string {
	d := s.Description
	var notes []string
	if s.Default != nil {
		notes = append(notes, fmt.Sprintf("Default: `%v`.", s.Default))
	}
	if s.Maximum != nil && s.Type == "integer" {
		notes = append(notes, fmt.Sprintf("Maximum: `%v`.", *s.Maximum))
	}
	if len(notes) > 0 {
		d = strings.TrimSpace(d + " " + strings.Join(notes, " "))
	}
	return d
}

func marks(op *Operation) string {
	switch {
	case op.Admin:
		return " *admin*"
	case op.Core:
		return " *core*"
	}
	return ""
}

func markLine(op *Operation) string {
	var tags []string
	if op.Core {
		tags = append(tags, "core")
	}
	if op.Admin {
		tags = append(tags, "admin")
	}
	if op.ReadOnly {
		tags = append(tags, "read-only")
	}
	if op.Destructive {
		tags = append(tags, "destructive")
	}
	if len(tags) == 0 {
		return ""
	}
	return " *(" + strings.Join(tags, ", ") + ")*"
}

// cell makes text safe inside a Markdown table cell.
func cell(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "|", "\\|"), "\n", " ")
}

// OpenAPI returns an OpenAPI 3.1 description of the HTTP API, generated from
// the operation registry.
func OpenAPI(s *Service, version string) map[string]any {
	errorSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"error": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"code":    map[string]any{"type": "string", "description": "Stable machine-readable category. Branch on this."},
					"message": map[string]any{"type": "string", "description": "Explanation written to help the caller fix the request."},
					"details": map[string]any{"type": "object", "description": "Structured context, when there is any."},
				},
				"required": []string{"code", "message"},
			},
		},
		"required": []string{"error"},
	}
	paths := map[string]any{}
	for _, op := range s.Operations() {
		paths["/v1/"+op.Name] = map[string]any{
			"post": map[string]any{
				"operationId": op.Name,
				"summary":     op.Summary,
				"description": op.Doc(),
				"tags":        []string{op.Group},
				"requestBody": map[string]any{
					"required": len(op.Input.Required) > 0,
					"content":  map[string]any{"application/json": map[string]any{"schema": op.Input}},
				},
				"responses": map[string]any{
					"200": map[string]any{
						"description": "The operation's result.",
						"content":     map[string]any{"application/json": map[string]any{"schema": op.Output}},
					},
					"default": map[string]any{
						"description": "The operation failed. See the error code.",
						"content": map[string]any{"application/json": map[string]any{
							"schema": map[string]any{"$ref": "#/components/schemas/Error"},
						}},
					},
				},
			},
		}
	}
	tags := make([]any, len(Groups))
	for i, g := range Groups {
		tags[i] = map[string]any{"name": g.Name, "description": g.About}
	}
	return map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "Holdfast",
			"version":     version,
			"description": "Durable memory and state for long-running AI agents. Every operation is a POST with a JSON object body.",
			"license":     map[string]any{"name": "Apache-2.0", "identifier": "Apache-2.0"},
		},
		"tags":  tags,
		"paths": paths,
		"components": map[string]any{
			"schemas": map[string]any{"Error": errorSchema},
			"securitySchemes": map[string]any{
				"bearer": map[string]any{"type": "http", "scheme": "bearer", "description": "An API key, when the server is configured with keys."},
			},
		},
		"security": []any{map[string]any{}, map[string]any{"bearer": []string{}}},
	}
}
