package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
)

// The demo starts a copy of its own executable as the first session. Under
// "go test" that executable is the test binary, so it has to be able to play
// that part too.
func TestMain(m *testing.M) {
	if dir := os.Getenv(childEnv); dir != "" {
		if err := firstSession(context.Background(), dir, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "session 1:", err)
			os.Exit(1)
		}
		return
	}
	os.Exit(m.Run())
}

// The demo is documentation that has to stay true: run it, crash included.
func TestDemoRuns(t *testing.T) {
	var out bytes.Buffer
	if err := run(context.Background(), t.TempDir(), &out); err != nil {
		t.Fatalf("%v\noutput so far:\n%s", err, out.String())
	}
	for _, want := range []string{
		"KILLED with SIGKILL",
		fmt.Sprintf("acknowledged writes found: %d of %d", killAfter, killAfter),
		"memory: The payments service deploys with a canary",
		`plan:   next step = "canary deploy" (version 1)`,
		`resumed at "canary deploy", attempt 2 (plan is now version 2)`,
		"the plan was still version 1",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the output does not contain %q:\n%s", want, out.String())
		}
	}
}
