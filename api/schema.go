package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/ravistakumar/holdfast/internal/jsonx"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// Schema is a JSON Schema, limited to the keywords that every consumer of
// tool definitions understands (OpenAPI 3.1, MCP clients, and the function
// calling formats of the major model providers).
//
// Schemas are generated from Go types by SchemaOf, so the documented contract
// cannot drift from the code that implements it. Struct tags supply what the
// type system cannot express:
//
//	json:"name,omitempty"   property name; a field without omitempty is required
//	desc:"..."              description
//	enum:"a,b,c"            allowed values of a string
//	default:"10"            value used when the field is omitted
//	min:"1" max:"100"       numeric bounds
type Schema struct {
	// Name is the Go type name of an object schema, used to refer to shared
	// record types in documentation. It is not part of the JSON form.
	Name        string
	Type        string
	Description string
	Format      string
	Enum        []string
	Default     any
	Minimum     *float64
	Maximum     *float64
	Items       *Schema
	// Properties are kept in declaration order, which is the order a reader
	// (human or model) should meet them in: the important fields come first.
	Properties []Property
	Required   []string
	// Closed marks an object that accepts no properties beyond those listed.
	Closed bool
	// Values is the schema of an object's values when its keys are free-form.
	Values *Schema
}

// Property is one named member of an object schema.
type Property struct {
	Name   string
	Schema *Schema
}

// Property returns the schema of the named property, or nil.
func (s *Schema) Property(name string) *Schema {
	for _, p := range s.Properties {
		if p.Name == name {
			return p.Schema
		}
	}
	return nil
}

// MarshalJSON writes the schema with properties in declaration order.
func (s *Schema) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	first := true
	field := func(name string, value any) error {
		enc, err := jsonx.Marshal(value)
		if err != nil {
			return err
		}
		if !first {
			b.WriteByte(',')
		}
		first = false
		b.WriteString(strconv.Quote(name))
		b.WriteByte(':')
		b.Write(enc)
		return nil
	}
	var err error
	add := func(name string, value any) {
		if err == nil {
			err = field(name, value)
		}
	}
	if s.Type != "" {
		add("type", s.Type)
	}
	if s.Description != "" {
		add("description", s.Description)
	}
	if s.Format != "" {
		add("format", s.Format)
	}
	if len(s.Enum) > 0 {
		add("enum", s.Enum)
	}
	if s.Default != nil {
		add("default", s.Default)
	}
	if s.Minimum != nil {
		add("minimum", *s.Minimum)
	}
	if s.Maximum != nil {
		add("maximum", *s.Maximum)
	}
	if s.Items != nil {
		add("items", s.Items)
	}
	if len(s.Properties) > 0 {
		var props bytes.Buffer
		props.WriteByte('{')
		for i, p := range s.Properties {
			if i > 0 {
				props.WriteByte(',')
			}
			enc, perr := jsonx.Marshal(p.Schema)
			if perr != nil {
				return nil, perr
			}
			props.WriteString(strconv.Quote(p.Name))
			props.WriteByte(':')
			props.Write(enc)
		}
		props.WriteByte('}')
		add("properties", json.RawMessage(props.Bytes()))
	}
	if len(s.Required) > 0 {
		add("required", s.Required)
	}
	switch {
	case s.Closed:
		add("additionalProperties", false)
	case s.Values != nil:
		add("additionalProperties", s.Values)
	}
	if err != nil {
		return nil, err
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

var (
	timeType = reflect.TypeOf(time.Time{})
	rawType  = reflect.TypeOf(json.RawMessage(nil))
)

// SchemaOf derives the schema of a Go type. With closed set, object schemas
// reject unknown properties; request schemas are closed because the decoder
// is strict, response schemas are open so that fields can be added later
// without breaking clients that validate.
func SchemaOf(t reflect.Type, closed bool) *Schema {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch {
	case t == timeType:
		return &Schema{Type: "string", Format: "date-time"}
	case t == rawType:
		return &Schema{} // any JSON value
	}
	switch t.Kind() {
	case reflect.String:
		return &Schema{Type: "string"}
	case reflect.Bool:
		return &Schema{Type: "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return &Schema{Type: "integer"}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		zero := 0.0
		return &Schema{Type: "integer", Minimum: &zero}
	case reflect.Float32, reflect.Float64:
		return &Schema{Type: "number"}
	case reflect.Slice, reflect.Array:
		return &Schema{Type: "array", Items: SchemaOf(t.Elem(), closed)}
	case reflect.Map:
		s := &Schema{Type: "object"}
		if t.Elem().Kind() != reflect.Interface {
			s.Values = SchemaOf(t.Elem(), closed)
		}
		return s
	case reflect.Interface:
		return &Schema{}
	case reflect.Struct:
		s := &Schema{Name: t.Name(), Type: "object", Closed: closed}
		addFields(s, t, closed)
		return s
	}
	panic(fmt.Sprintf("api: no JSON Schema for Go type %s", t))
}

// addFields appends the properties of struct type t to s, flattening
// embedded structs the way encoding/json does.
func addFields(s *Schema, t reflect.Type, closed bool) {
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		name, opts, _ := strings.Cut(tag, ",")
		if name == "-" {
			continue
		}
		if f.Anonymous && name == "" {
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Struct {
				addFields(s, ft, closed)
				continue
			}
		}
		if !f.IsExported() {
			continue
		}
		if name == "" {
			name = f.Name
		}
		p := SchemaOf(f.Type, closed)
		p.Description = f.Tag.Get("desc")
		if v := f.Tag.Get("enum"); v != "" {
			p.Enum = strings.Split(v, ",")
		}
		if v := f.Tag.Get("default"); v != "" {
			p.Default = parseDefault(p.Type, v)
		}
		if v := f.Tag.Get("min"); v != "" {
			p.Minimum = parseBound(v)
		}
		if v := f.Tag.Get("max"); v != "" {
			p.Maximum = parseBound(v)
		}
		s.Properties = append(s.Properties, Property{Name: name, Schema: p})
		if !strings.Contains(opts, "omitempty") {
			s.Required = append(s.Required, name)
		}
	}
}

func parseDefault(typ, v string) any {
	switch typ {
	case "integer":
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	case "number":
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			return n
		}
	case "boolean":
		if b, err := strconv.ParseBool(v); err == nil {
			return b
		}
	default:
		return v
	}
	panic(fmt.Sprintf("api: default %q is not a valid %s", v, typ))
}

func parseBound(v string) *float64 {
	n, err := strconv.ParseFloat(v, 64)
	if err != nil {
		panic(fmt.Sprintf("api: bound %q is not a number", v))
	}
	return &n
}

// TypeName describes a schema's type in a few words, for documentation and
// error messages.
func (s *Schema) TypeName() string {
	switch s.Type {
	case "":
		return "any JSON"
	case "object":
		if s.Name != "" {
			return s.Name
		}
	case "array":
		return "array of " + s.Items.TypeName()
	case "string":
		switch {
		case s.Format == "date-time":
			return "timestamp"
		case len(s.Enum) > 0:
			return "string, one of " + strings.Join(s.Enum, " | ")
		}
	}
	return s.Type
}
