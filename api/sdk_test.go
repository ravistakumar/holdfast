package api

import (
	"context"
	"os"
	"strings"
	"testing"
)

// sdkFiles maps each SDK language to its generated file.
var sdkFiles = map[string]string{
	"python":     "../sdk/python/holdfast/_generated.py",
	"typescript": "../sdk/typescript/src/generated.ts",
}

// TestSDKsAreUpToDate fails when a client library's generated layer differs
// from what the registry generates: an operation, argument or result changed
// and `make sdk` was not run.
func TestSDKsAreUpToDate(t *testing.T) {
	s := newService(t, Options{})
	for _, lang := range SDKLanguages {
		path := sdkFiles[lang]
		want, err := SDK(s, lang)
		if err != nil {
			t.Fatal(err)
		}
		if os.Getenv("HOLDFAST_UPDATE_DOCS") != "" {
			if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run `make sdk` to generate it)", err)
		}
		if string(got) != want {
			t.Errorf("%s is out of date with the operation registry; run `make sdk`", path)
		}
	}
}

func TestSDKHasAMethodPerOperation(t *testing.T) {
	s := newService(t, Options{})
	py, err := SDK(s, "python")
	if err != nil {
		t.Fatal(err)
	}
	ts, err := SDK(s, "typescript")
	if err != nil {
		t.Fatal(err)
	}
	for _, op := range s.Operations() {
		if !strings.Contains(py, "\n    def "+op.Name+"(\n") {
			t.Errorf("python: no method %s", op.Name)
		}
		if !strings.Contains(ts, "\n  "+camel(op.Name)+"(") {
			t.Errorf("typescript: no method %s", camel(op.Name))
		}
		if !strings.Contains(py, "class "+pascal(op.Name)+"Result:") || !strings.Contains(ts, "export interface "+pascal(op.Name)+"Args {") {
			t.Errorf("%s: missing its argument or result type", op.Name)
		}
	}
	// A keyword argument cannot be called from; the wire name stays "from".
	if !strings.Contains(py, "from_: str,") || !strings.Contains(py, `"from": from_,`) {
		t.Error("python: entity_merge's from is not renamed from_")
	}
	// namespace_delete must never be given the client's default namespace.
	if !strings.Contains(py, `self._call("namespace_delete", arguments, False)`) ||
		!strings.Contains(ts, `this.send("namespace_delete", args, false)`) ||
		!strings.Contains(ts, `this.send("memory_add", args, true)`) {
		t.Error("the namespace default is applied to the wrong operations")
	}
}

// TestSDKFollowsTheRegistry checks that the generated code is derived from
// the registry, so that the staleness test catches a change to it.
func TestSDKFollowsTheRegistry(t *testing.T) {
	s := newService(t, Options{})
	before, _ := SDK(s, "python")
	s.ops = append(s.ops, define(Operation{Name: "widget_frob", Summary: "Frob a widget.", Group: "memory"},
		func(context.Context, *Service, *memoryGetParams) (*memoryResult, error) { return nil, nil }))
	for _, lang := range SDKLanguages {
		after, err := SDK(s, lang)
		if err != nil {
			t.Fatal(err)
		}
		if lang == "python" && after == before {
			t.Error("adding an operation did not change the generated code")
		}
		if !strings.Contains(after, "WidgetFrobResult") {
			t.Errorf("%s: the new operation has no result type", lang)
		}
	}
	if _, err := SDK(s, "cobol"); err == nil {
		t.Error("an unknown language should be an error")
	}
}
