package api

import (
	"fmt"
	"sort"
	"strings"
)

// This file generates the typed layer of the client libraries in sdk/: one
// method per operation, a typed argument list and result record for each,
// and the shared record types (Memory, StateDoc, Event, ...). Everything is
// read from the same schemas that the HTTP reference and the MCP tool list
// are built from, so a client cannot disagree with the server about what an
// operation takes or returns. The hand-written part of each library (the
// transport, the error class, helpers) sits on top of the generated file.
//
// Wire names are kept as they are: fields stay snake_case in both languages,
// because they are the JSON the server reads and writes. Only method names
// follow each language's convention (memory_add in Python, memoryAdd in
// TypeScript).

// SDKLanguages lists the languages SDK can generate.
var SDKLanguages = []string{"python", "typescript"}

// SDK returns the generated source of a client library's typed layer, in the
// given language: "python" (sdk/python/holdfast/_generated.py) or
// "typescript" (sdk/typescript/src/generated.ts).
func SDK(s *Service, language string) (string, error) {
	m, err := newSDKModel(s)
	if err != nil {
		return "", err
	}
	switch language {
	case "python":
		return m.python(), nil
	case "typescript":
		return m.typescript(), nil
	}
	return "", fmt.Errorf("no SDK generator for %q; choose one of %s", language, strings.Join(SDKLanguages, ", "))
}

// sdkModel is the registry seen as a library: operations with named argument
// and result types, and the record types they refer to.
type sdkModel struct {
	ops     []sdkOp
	records []*sdkRecord       // sorted by name
	names   map[*Schema]string // the type name of every record schema met
	byName  map[string]*sdkRecord
}

type sdkOp struct {
	*Operation
	argsName   string // MemoryAddArgs
	resultName string // MemoryAddResult
	// namespaced is true when the operation takes an optional namespace,
	// which a client fills in with its own default. (namespace_delete
	// requires one and never gets a default: deleting must be explicit.)
	namespaced bool
}

// sdkRecord is an object type with named properties.
type sdkRecord struct {
	name   string
	schema *Schema
	// input records are written by the caller (arguments), output records
	// read from the server. A Go type used both ways becomes two types,
	// because the languages type them differently (a TypedDict to write, a
	// dataclass to read; a Date is accepted for a timestamp on the way in).
	input bool
}

func newSDKModel(s *Service) (*sdkModel, error) {
	m := &sdkModel{names: map[*Schema]string{}, byName: map[string]*sdkRecord{}}
	reserved := map[string]string{}
	for _, op := range s.Operations() {
		o := sdkOp{Operation: op, argsName: pascal(op.Name) + "Args", resultName: pascal(op.Name) + "Result"}
		if p := op.Input.Property("namespace"); p != nil && !contains(op.Input.Required, "namespace") {
			o.namespaced = true
		}
		reserved[o.argsName], reserved[o.resultName] = op.Name, op.Name
		m.ops = append(m.ops, o)
	}
	// Walk inputs first so that a name used both ways is known as an input
	// when the output side meets it; then rename the input side.
	type use struct {
		schema *Schema
		input  bool
	}
	var uses []use
	var walk func(s *Schema, hint string, input bool)
	walk = func(s *Schema, hint string, input bool) {
		switch {
		case s == nil:
		case s.Type == "array":
			walk(s.Items, hint, input)
		case s.Type == "object" && len(s.Properties) > 0:
			name := s.Name
			if name == "" {
				name = hint
			}
			m.names[s] = name
			uses = append(uses, use{s, input})
			for _, p := range s.Properties {
				walk(p.Schema, name+pascal(p.Name), input)
			}
		case s.Type == "object" && s.Values != nil:
			walk(s.Values, hint, input)
		}
	}
	for _, o := range m.ops {
		for _, p := range o.Input.Properties {
			walk(p.Schema, o.argsName+pascal(p.Name), true)
		}
		for _, p := range o.Output.Properties {
			walk(p.Schema, o.resultName+pascal(p.Name), false)
		}
	}
	both := map[string][2]bool{}
	for _, u := range uses {
		b := both[m.names[u.schema]]
		if u.input {
			b[0] = true
		} else {
			b[1] = true
		}
		both[m.names[u.schema]] = b
	}
	for _, u := range uses {
		name := m.names[u.schema]
		if b := both[name]; u.input && b[0] && b[1] {
			name += "Input"
			m.names[u.schema] = name
		}
		if op, clash := reserved[name]; clash {
			return nil, fmt.Errorf("sdk: record type %s has the name of the arguments or result of %s; rename the Go type", name, op)
		}
		if r, seen := m.byName[name]; seen {
			if !sameShape(r.schema, u.schema) {
				return nil, fmt.Errorf("sdk: two different record types are both called %s; rename one of the Go types", name)
			}
			continue
		}
		r := &sdkRecord{name: name, schema: u.schema, input: u.input}
		m.byName[name] = r
		m.records = append(m.records, r)
	}
	sort.Slice(m.records, func(i, j int) bool { return m.records[i].name < m.records[j].name })
	return m, nil
}

// sameShape reports whether two object schemas have the same properties, in
// the same order, with the same requiredness.
func sameShape(a, b *Schema) bool {
	if len(a.Properties) != len(b.Properties) || strings.Join(a.Required, ",") != strings.Join(b.Required, ",") {
		return false
	}
	for i := range a.Properties {
		if a.Properties[i].Name != b.Properties[i].Name || a.Properties[i].Schema.Type != b.Properties[i].Schema.Type {
			return false
		}
	}
	return true
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// pascal turns memory_add into MemoryAdd.
func pascal(snake string) string {
	var b strings.Builder
	for _, part := range strings.Split(snake, "_") {
		if part != "" {
			b.WriteString(strings.ToUpper(part[:1]) + part[1:])
		}
	}
	return b.String()
}

// camel turns memory_add into memoryAdd.
func camel(snake string) string {
	p := pascal(snake)
	return strings.ToLower(p[:1]) + p[1:]
}

// wrapText breaks text into lines of at most width characters.
func wrapText(text string, width int) []string {
	var lines []string
	line := ""
	for _, word := range strings.Fields(text) {
		if line != "" && len(line)+1+len(word) > width {
			lines = append(lines, line)
			line = ""
		}
		if line != "" {
			line += " "
		}
		line += word
	}
	if line != "" {
		lines = append(lines, line)
	}
	return lines
}

// fieldDoc is a property's description with its default and bounds.
func fieldDoc(s *Schema) string {
	d := describe(s)
	if s.Type == "string" && s.Format == "date-time" && d == "" {
		d = "RFC 3339 timestamp."
	}
	return d
}

// ---- Python -----------------------------------------------------------------

var pythonKeywords = map[string]bool{
	"False": true, "None": true, "True": true, "and": true, "as": true, "assert": true, "async": true,
	"await": true, "break": true, "class": true, "continue": true, "def": true, "del": true, "elif": true,
	"else": true, "except": true, "finally": true, "for": true, "from": true, "global": true, "if": true,
	"import": true, "in": true, "is": true, "lambda": true, "nonlocal": true, "not": true, "or": true,
	"pass": true, "raise": true, "return": true, "try": true, "while": true, "with": true, "yield": true,
}

// pyName is a wire name as a Python identifier: from becomes from_.
func pyName(name string) string {
	if pythonKeywords[name] {
		return name + "_"
	}
	return name
}

// pyType is the annotation for a schema.
func (m *sdkModel) pyType(s *Schema, input bool) string {
	switch s.Type {
	case "":
		return "Any"
	case "string":
		if input && s.Format == "date-time" {
			return "Union[str, datetime]"
		}
		if input && len(s.Enum) > 0 {
			quoted := make([]string, len(s.Enum))
			for i, v := range s.Enum {
				quoted[i] = fmt.Sprintf("%q", v)
			}
			return "Literal[" + strings.Join(quoted, ", ") + "]"
		}
		return "str"
	case "boolean":
		return "bool"
	case "integer":
		return "int"
	case "number":
		return "float"
	case "array":
		return "List[" + m.pyType(s.Items, input) + "]"
	case "object":
		if name, ok := m.names[s]; ok {
			return name
		}
		if s.Values != nil {
			return "Dict[str, " + m.pyType(s.Values, input) + "]"
		}
		return "Dict[str, Any]"
	}
	return "Any"
}

// pyConvert returns the expression that turns the JSON value expr into the
// typed value of s, or "" when the JSON value is already that.
func (m *sdkModel) pyConvert(s *Schema, expr string, depth int) string {
	v := fmt.Sprintf("v%d", depth)
	switch {
	case s.Type == "object" && m.names[s] != "":
		return fmt.Sprintf("%s._from_json(%s)", m.names[s], expr)
	case s.Type == "array":
		if inner := m.pyConvert(s.Items, v, depth+1); inner != "" {
			return fmt.Sprintf("[%s for %s in %s]", inner, v, expr)
		}
	case s.Type == "object" && s.Values != nil:
		if inner := m.pyConvert(s.Values, v, depth+1); inner != "" {
			return fmt.Sprintf("{k%d: %s for k%d, %s in %s.items()}", depth, inner, depth, v, expr)
		}
	}
	return ""
}

func pyDocstring(b *strings.Builder, indent string, paragraphs ...string) {
	var lines []string
	for _, p := range paragraphs {
		if p == "" {
			continue
		}
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, strings.Split(p, "\n")...)
	}
	if len(lines) == 0 {
		return
	}
	for i := range lines {
		if i > 0 && lines[i] != "" {
			lines[i] = indent + lines[i]
		}
	}
	text := strings.Join(lines, "\n")
	text = strings.ReplaceAll(text, `\`, `\\`)
	text = strings.ReplaceAll(text, `"""`, `\"\"\"`)
	if strings.HasSuffix(text, `"`) {
		text += " "
	}
	if len(lines) == 1 {
		fmt.Fprintf(b, "%s\"\"\"%s\"\"\"\n", indent, text)
		return
	}
	fmt.Fprintf(b, "%s\"\"\"%s\n%s\"\"\"\n", indent, text, indent)
}

// pyWrapped wraps text and indents continuation lines.
func pyWrapped(text string, width int, hang string) string {
	return strings.Join(wrapText(text, width), "\n"+hang)
}

func (m *sdkModel) python() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	w("# Code generated by `holdfast ops --sdk python` from the operation registry. DO NOT EDIT.\n")
	w("# Run `make sdk` after changing an operation in api/ops.go or the types it uses.\n")
	w("\"\"\"The typed layer of the Holdfast client: one method per operation, and the records they return.\n\n")
	w("Use it through :class:`holdfast.Holdfast`, which supplies the transport.\n\"\"\"\n\n")
	w("from __future__ import annotations\n\n")
	w("from dataclasses import dataclass, field\n")
	w("from datetime import datetime\n")
	w("from typing import Any, Dict, List, Literal, Optional, TypedDict, Union\n\n")
	w("__all__ = [\n")
	for _, r := range m.records {
		w("    %q,\n", r.name)
	}
	for _, o := range m.ops {
		w("    %q,\n", o.resultName)
	}
	w("]\n\n")

	for _, r := range m.records {
		if r.input {
			m.pyInputRecord(&b, r.name, r.schema)
		} else {
			m.pyOutputRecord(&b, r.name, r.schema, "")
		}
	}
	for _, o := range m.ops {
		m.pyOutputRecord(&b, o.resultName, o.Output, "The result of "+o.Name+".")
	}

	w("\nclass Operations:\n")
	pyDocstring(&b, "    ", "Every Holdfast operation as a typed method.",
		"A subclass supplies _call, which sends the arguments to the server and returns the\n"+
			"decoded JSON result. Arguments left as None are not sent, and the server applies its\n"+
			"documented default.")
	w("\n    def _call(self, operation: str, arguments: Dict[str, Any], namespaced: bool) -> Dict[str, Any]:\n")
	w("        raise NotImplementedError\n")
	for _, o := range m.ops {
		m.pyMethod(&b, o)
	}
	return b.String()
}

func (m *sdkModel) pyInputRecord(b *strings.Builder, name string, s *Schema) {
	w := func(format string, args ...any) { fmt.Fprintf(b, format, args...) }
	var required, optional []Property
	for _, p := range s.Properties {
		if contains(s.Required, p.Name) {
			required = append(required, p)
		} else {
			optional = append(optional, p)
		}
	}
	// TypedDict can mark keys optional per class only (Python 3.9 has no
	// NotRequired), so required keys go in a base class.
	base := "TypedDict"
	if len(required) > 0 {
		base = "_" + name + "Required"
		w("\nclass %s(TypedDict):\n", base)
		for _, p := range required {
			w("    %s: %s\n", p.Name, m.pyType(p.Schema, true))
		}
		w("\n")
	}
	w("\nclass %s(%s, total=False):\n", name, base)
	docs := []string{name + ", as passed in arguments. A dict with these keys:"}
	for _, p := range s.Properties {
		line := p.Name
		if d := fieldDoc(p.Schema); d != "" {
			line += ": " + d
		}
		docs = append(docs, pyWrapped(line, 88, "    "))
	}
	pyDocstring(b, "    ", strings.Join(docs, "\n"))
	if len(optional) > 0 {
		w("\n")
	}
	for _, p := range optional {
		w("    %s: %s\n", p.Name, m.pyType(p.Schema, true))
	}
	w("\n")
}

func (m *sdkModel) pyOutputRecord(b *strings.Builder, name string, s *Schema, doc string) {
	w := func(format string, args ...any) { fmt.Fprintf(b, format, args...) }
	w("\n@dataclass\nclass %s:\n", name)
	if doc == "" {
		doc = name + ", as returned by the server."
	}
	pyDocstring(b, "    ", doc)
	w("\n")
	// Fields with a default must follow those without.
	var ordered []Property
	for _, p := range s.Properties {
		if contains(s.Required, p.Name) {
			ordered = append(ordered, p)
		}
	}
	for _, p := range s.Properties {
		if !contains(s.Required, p.Name) {
			ordered = append(ordered, p)
		}
	}
	for _, p := range ordered {
		t := m.pyType(p.Schema, false)
		switch {
		case contains(s.Required, p.Name):
			w("    %s: %s\n", pyName(p.Name), t)
		case p.Schema.Type == "array":
			w("    %s: %s = field(default_factory=list)\n", pyName(p.Name), t)
		case p.Schema.Type == "object" && m.names[p.Schema] == "":
			w("    %s: %s = field(default_factory=dict)\n", pyName(p.Name), t)
		case p.Schema.Type == "boolean":
			w("    %s: bool = False\n", pyName(p.Name))
		default:
			w("    %s: Optional[%s] = None\n", pyName(p.Name), t)
		}
		if d := fieldDoc(p.Schema); d != "" {
			pyDocstring(b, "    ", pyWrapped(d, 88, ""))
		}
	}
	w("\n    @classmethod\n    def _from_json(cls, data: Dict[str, Any]) -> %q:\n", name)
	if len(ordered) == 0 {
		w("        return cls()\n\n")
		return
	}
	w("        return cls(\n")
	for _, p := range ordered {
		key := fmt.Sprintf("data[%q]", p.Name)
		if contains(s.Required, p.Name) {
			if c := m.pyConvert(p.Schema, key, 0); c != "" {
				key = c
			}
		} else {
			get := fmt.Sprintf("data.get(%q)", p.Name)
			switch {
			case p.Schema.Type == "array":
				key = fmt.Sprintf("%s or []", get)
				if c := m.pyConvert(p.Schema, "("+key+")", 0); c != "" {
					key = c
				}
			case p.Schema.Type == "object" && m.names[p.Schema] == "":
				key = fmt.Sprintf("%s or {}", get)
				if c := m.pyConvert(p.Schema, "("+key+")", 0); c != "" {
					key = c
				}
			case p.Schema.Type == "boolean":
				key = fmt.Sprintf("bool(%s)", get)
			default:
				key = get
				if c := m.pyConvert(p.Schema, fmt.Sprintf("data[%q]", p.Name), 0); c != "" {
					key = fmt.Sprintf("None if %s is None else %s", get, c)
				}
			}
		}
		w("            %s=%s,\n", pyName(p.Name), key)
	}
	w("        )\n\n")
}

func (m *sdkModel) pyMethod(b *strings.Builder, o sdkOp) {
	w := func(format string, args ...any) { fmt.Fprintf(b, format, args...) }
	in := o.Input
	w("\n    def %s(\n        self,\n", o.Name)
	if len(in.Properties) > 0 {
		w("        *,\n")
	}
	var ordered []Property
	for _, p := range in.Properties {
		if contains(in.Required, p.Name) {
			ordered = append(ordered, p)
		}
	}
	for _, p := range in.Properties {
		if !contains(in.Required, p.Name) {
			ordered = append(ordered, p)
		}
	}
	for _, p := range ordered {
		t := m.pyType(p.Schema, true)
		if contains(in.Required, p.Name) {
			w("        %s: %s,\n", pyName(p.Name), t)
		} else {
			w("        %s: Optional[%s] = None,\n", pyName(p.Name), t)
		}
	}
	w("    ) -> %s:\n", o.resultName)

	doc := []string{pyWrapped(o.Summary, 88, "")}
	if o.Description != "" {
		doc = append(doc, pyWrapped(o.Description, 88, ""))
	}
	if len(ordered) > 0 {
		args := []string{"Args:"}
		for _, p := range ordered {
			d := fieldDoc(p.Schema)
			if p.Name == "namespace" && o.namespaced {
				d = "Namespace to work in. Defaults to the client's namespace."
			}
			args = append(args, "    "+pyWrapped(pyName(p.Name)+": "+d, 84, "        "))
		}
		doc = append(doc, strings.Join(args, "\n"))
	}
	doc = append(doc, "Returns:\n    "+pyWrapped(o.resultName+": "+resultSummary(o.Output), 84, "    "))
	pyDocstring(b, "        ", doc...)
	if len(in.Properties) == 0 {
		w("        arguments: Dict[str, Any] = {}\n")
	} else {
		w("        arguments: Dict[str, Any] = {\n")
		for _, p := range in.Properties {
			w("            %q: %s,\n", p.Name, pyName(p.Name))
		}
		w("        }\n")
	}
	w("        return %s._from_json(self._call(%q, arguments, %s))\n", o.resultName, o.Name, map[bool]string{true: "True", false: "False"}[o.namespaced])
}

// resultSummary lists a result's fields in one sentence.
func resultSummary(s *Schema) string {
	names := make([]string, len(s.Properties))
	for i, p := range s.Properties {
		names[i] = p.Name
	}
	if len(names) == 1 {
		return "the result, with its field " + names[0] + "."
	}
	return "the result, with the fields " + strings.Join(names, ", ") + "."
}

// ---- TypeScript -------------------------------------------------------------

func (m *sdkModel) tsType(s *Schema, input bool) string {
	switch s.Type {
	case "":
		return "unknown"
	case "string":
		if input && s.Format == "date-time" {
			return "string | Date"
		}
		if input && len(s.Enum) > 0 {
			quoted := make([]string, len(s.Enum))
			for i, v := range s.Enum {
				quoted[i] = fmt.Sprintf("%q", v)
			}
			return strings.Join(quoted, " | ")
		}
		return "string"
	case "boolean":
		return "boolean"
	case "integer", "number":
		return "number"
	case "array":
		inner := m.tsType(s.Items, input)
		if strings.Contains(inner, " ") {
			inner = "(" + inner + ")"
		}
		return inner + "[]"
	case "object":
		if name, ok := m.names[s]; ok {
			return name
		}
		if s.Values != nil {
			// Not Record<>: the log's record type is called Record.
			return "{ [key: string]: " + m.tsType(s.Values, input) + " }"
		}
		return "{ [key: string]: unknown }"
	}
	return "unknown"
}

func tsDoc(b *strings.Builder, indent, text string) {
	if text == "" {
		return
	}
	text = strings.ReplaceAll(text, "*/", "*\\/")
	lines := strings.Split(text, "\n")
	if len(lines) == 1 && len(text) < 90 {
		fmt.Fprintf(b, "%s/** %s */\n", indent, text)
		return
	}
	fmt.Fprintf(b, "%s/**\n", indent)
	for _, l := range lines {
		if l == "" {
			fmt.Fprintf(b, "%s *\n", indent)
		} else {
			fmt.Fprintf(b, "%s * %s\n", indent, l)
		}
	}
	fmt.Fprintf(b, "%s */\n", indent)
}

func (m *sdkModel) tsInterface(b *strings.Builder, name string, s *Schema, input bool, doc string) {
	tsDoc(b, "", doc)
	fmt.Fprintf(b, "export interface %s {\n", name)
	for _, p := range s.Properties {
		tsDoc(b, "  ", strings.Join(wrapText(fieldDoc(p.Schema), 96), "\n"))
		opt := "?"
		if contains(s.Required, p.Name) {
			opt = ""
		}
		fmt.Fprintf(b, "  %s%s: %s;\n", p.Name, opt, m.tsType(p.Schema, input))
	}
	fmt.Fprintf(b, "}\n\n")
}

func (m *sdkModel) typescript() string {
	var b strings.Builder
	w := func(format string, args ...any) { fmt.Fprintf(&b, format, args...) }

	w("// Code generated by `holdfast ops --sdk typescript` from the operation registry. DO NOT EDIT.\n")
	w("// Run `make sdk` after changing an operation in api/ops.go or the types it uses.\n\n")
	w("// Field names are the JSON the server reads and writes, so they stay snake_case.\n")
	w("// Timestamps are RFC 3339 strings; a Date is accepted wherever one is passed in.\n\n")

	w("// ---- records ----\n\n")
	for _, r := range m.records {
		doc := r.name + ", as returned by the server."
		if r.input {
			doc = r.name + ", as passed in arguments."
		}
		m.tsInterface(&b, r.name, r.schema, r.input, doc)
	}
	w("// ---- arguments and results ----\n\n")
	for _, o := range m.ops {
		m.tsInterface(&b, o.argsName, o.Input, true, "The arguments of "+o.Name+".")
		m.tsInterface(&b, o.resultName, o.Output, false, "The result of "+o.Name+".")
	}

	w("// ---- operations ----\n\n")
	tsDoc(&b, "", "Every Holdfast operation as a typed method. A subclass supplies send(), which sends\n"+
		"the arguments to the server and returns the decoded JSON result.")
	w("export abstract class Operations {\n")
	tsDoc(&b, "  ", "Send one operation. namespaced is true when the operation takes an optional\nnamespace that the client may fill in with its default.")
	w("  protected abstract send(operation: string, args: object, namespaced: boolean): Promise<unknown>;\n")
	for _, o := range m.ops {
		w("\n")
		doc := strings.Join(wrapText(o.Summary, 96), "\n")
		if o.Description != "" {
			doc += "\n\n" + strings.Join(wrapText(o.Description, 96), "\n")
		}
		doc += "\n\n@see https://github.com/ravistakumar/holdfast/blob/main/docs/api.md#" + o.Name
		tsDoc(&b, "  ", doc)
		namespaced := "false"
		if o.namespaced {
			namespaced = "true"
		}
		switch {
		case len(o.Input.Properties) == 0:
			w("  %s(): Promise<%s> {\n", camel(o.Name), o.resultName)
			w("    return this.send(%q, {}, %s) as Promise<%s>;\n  }\n", o.Name, namespaced, o.resultName)
		default:
			param := "args: " + o.argsName
			if len(o.Input.Required) == 0 {
				param += " = {}"
			}
			w("  %s(%s): Promise<%s> {\n", camel(o.Name), param, o.resultName)
			w("    return this.send(%q, args, %s) as Promise<%s>;\n  }\n", o.Name, namespaced, o.resultName)
		}
	}
	w("}\n")
	return b.String()
}
