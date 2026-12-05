package jsonx

import (
	"encoding/json"
	"testing"
)

type custom struct{ text string }

func (c custom) MarshalJSON() ([]byte, error) { return Marshal(c.text) }

func TestMarshal(t *testing.T) {
	v := map[string]any{
		"text":   "if a < b && b > c",
		"raw":    json.RawMessage(`{"html":"<b>&amp;</b>"}`),
		"custom": custom{"<tag>"},
		"n":      json.Number("12345678901234567890"),
	}
	got, err := Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"custom":"<tag>","n":12345678901234567890,"raw":{"html":"<b>&amp;</b>"},"text":"if a < b && b > c"}`
	if string(got) != want {
		t.Errorf("Marshal:\n got %s\nwant %s", got, want)
	}

	// Apart from the escaping, the output is encoding/json's.
	for _, plain := range []any{nil, 1.5, "plain \"quoted\" \n text", []int{1, 2}, map[string]any{"a": nil}, struct {
		A int `json:"a"`
	}{1}} {
		a, _ := Marshal(plain)
		b, _ := json.Marshal(plain)
		if string(a) != string(b) {
			t.Errorf("Marshal(%v) = %s, json.Marshal gives %s", plain, a, b)
		}
	}

	indented, err := MarshalIndent(map[string]any{"a": []int{1}, "b": "<"})
	if err != nil || string(indented) != "{\n  \"a\": [\n    1\n  ],\n  \"b\": \"<\"\n}" {
		t.Errorf("MarshalIndent: %q, %v", indented, err)
	}
	if _, err := Marshal(func() {}); err == nil {
		t.Error("an unencodable value should fail")
	}
}
