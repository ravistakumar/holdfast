package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// The example is documentation that has to stay true: run it.
func TestExampleRuns(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), t.TempDir(), &out); err != nil {
		t.Fatalf("%v\noutput so far:\n%s", err, out.String())
	}
	for _, want := range []string{
		"recalled:    The staging database is pg-stage-2",
		`{"status":"running","step":2} (version 2)`,
		"stale write: refused (version_conflict)",
		"context:     2 memories, 1 events, 1 state documents, 2 entities",
		`{"status":"running","step":1}`,
		"after reopen: 2 memories, 1 state documents, 1 events, 2 entities",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output does not contain %q:\n%s", want, out.String())
		}
	}
}
