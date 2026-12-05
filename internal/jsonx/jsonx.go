// Package jsonx encodes JSON the way Holdfast writes it everywhere: to its
// log, in HTTP responses and in MCP tool results.
//
// encoding/json escapes <, > and & inside strings by default, so that JSON
// can be pasted into an HTML page. Holdfast's JSON is read by programs and by
// language models, for whom "a < b" is noise that costs tokens, and a
// stored value should come back the way it was sent. These functions encode
// without that escaping; the output is otherwise what encoding/json produces.
package jsonx

import (
	"bytes"
	"encoding/json"
)

// Marshal returns the JSON encoding of v.
func Marshal(v any) ([]byte, error) { return encode(v, "") }

// MarshalIndent returns the JSON encoding of v indented by two spaces, for
// output a person reads.
func MarshalIndent(v any) ([]byte, error) { return encode(v, "  ") }

func encode(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", indent)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}
