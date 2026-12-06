// Command demo shows in a few seconds what Holdfast is for: an agent's
// process dies without warning, and the next one picks up where it left off.
//
//	make demo        (or: go run ./examples/demo)
//
// It runs two "agent sessions" against one data directory. The first is a
// separate process that learns a few things, records its plan and starts a
// burst of writes; the demo kills it with SIGKILL partway through, the way an
// out-of-memory kill or a pulled plug would. The second session opens the
// same directory, checks that every write the first one was told had
// succeeded is there, and resumes the task from what it finds.
//
// Nothing is mocked and no network is used: this is the engine the server
// wraps, writing to a temporary directory with fsync on every write (the
// server's default).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/ravistakumar/holdfast/embed"
	"github.com/ravistakumar/holdfast/engine"
)

// childEnv, when set, makes this program the first agent session, writing to
// the directory it names.
const childEnv = "HOLDFAST_DEMO_SESSION_DIR"

// killAfter is how many burst writes the first session gets acknowledged
// before it is killed.
const killAfter = 200

func main() {
	if dir := os.Getenv(childEnv); dir != "" {
		if err := firstSession(context.Background(), dir, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, "session 1:", err)
			os.Exit(1)
		}
		return
	}
	dir, err := os.MkdirTemp("", "holdfast-demo-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	defer os.RemoveAll(dir)
	if err := run(context.Background(), dir, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.RemoveAll(dir)
		os.Exit(1)
	}
}

func open(dir string) (*engine.Engine, error) {
	return engine.Open(engine.Options{Dir: dir, Embedder: embed.NewHash(0)})
}

// firstSession is the agent that will not get to finish. It reports each
// acknowledged write on out as "ack <id>" so the parent knows what was
// promised, then keeps writing until it is killed.
func firstSession(ctx context.Context, dir string, out io.Writer) error {
	eng, err := open(dir)
	if err != nil {
		return err
	}
	ns := eng.Namespace("release-agent")

	if _, err := ns.AddMemories(ctx, []engine.MemoryInput{
		{Content: "The payments service deploys with a canary: 5% of traffic for 30 minutes before the rest.",
			Kind: "procedure", Entities: []engine.EntityRef{{Type: "service", Name: "payments"}}},
		{Content: "Ada owns the payments service and wants a message in #releases before any deploy.",
			Kind: "preference", Entities: []engine.EntityRef{{Type: "person", Name: "Ada"}, {Type: "service", Name: "payments"}}},
		{Content: "Release 4.2 was rolled back because the payments database migration locked the orders table.",
			Kind: "lesson", Entities: []engine.EntityRef{{Type: "service", Name: "payments"}}},
	}); err != nil {
		return err
	}
	if _, err := ns.PutState(ctx, engine.StatePut{
		Collection: "tasks", Key: "release-4.3",
		Value: json.RawMessage(`{"goal": "ship release 4.3", "done": ["build", "tests", "notify #releases"], "next": "canary deploy", "attempt": 1}`),
	}); err != nil {
		return err
	}
	if _, err := ns.AppendEvent(ctx, engine.EventInput{
		Type: "tool_call", Session: "session-1", Tool: "slack.post", Status: "ok",
		Payload: json.RawMessage(`{"channel": "#releases", "text": "Deploying 4.3 to payments in 10 minutes"}`),
	}); err != nil {
		return err
	}
	fmt.Fprintln(out, "ready")

	// The burst: observations from watching the canary, as fast as they
	// can be made durable. Each line is printed only after the write
	// returned, which is when a caller would be told it succeeded.
	for i := 1; ; i++ {
		res, err := ns.AppendEvent(ctx, engine.EventInput{
			Type: "observation", Session: "session-1",
			Payload: json.RawMessage(fmt.Sprintf(`{"canary_check": %d, "error_rate": 0.001}`, i)),
		})
		if err != nil {
			return err
		}
		fmt.Fprintln(out, "ack", res.ID)
	}
}

func run(ctx context.Context, dir string, out io.Writer) error {
	say := func(format string, args ...any) { fmt.Fprintf(out, format+"\n", args...) }

	say("Holdfast demo: an agent is killed mid-task, and the next session resumes it.")
	say("Data: a new temporary directory, removed at the end.")
	say("")
	say("Session 1  (its own process)")

	// --- Session 1, in its own process --------------------------------------
	self, err := os.Executable()
	if err != nil {
		return err
	}
	child := exec.Command(self, os.Args[1:]...)
	child.Env = append(os.Environ(), childEnv+"="+dir)
	child.Stderr = os.Stderr
	pipe, err := child.StdoutPipe()
	if err != nil {
		return err
	}
	if err := child.Start(); err != nil {
		return err
	}
	lines := bufio.NewScanner(pipe)
	if !lines.Scan() || lines.Text() != "ready" {
		child.Process.Kill()
		child.Wait()
		return fmt.Errorf("session 1 did not start: %q", lines.Text())
	}
	say("  learned 3 memories: canary procedure, Ada's rule, the 4.2 rollback lesson")
	say("  saved its plan:     tasks/release-4.3  next step = \"canary deploy\"")
	say("  logged a tool call: slack.post to #releases")
	say("  watching the canary, writing an observation per check...")

	acked := make([]string, 0, killAfter)
	for len(acked) < killAfter && lines.Scan() {
		if id, ok := strings.CutPrefix(lines.Text(), "ack "); ok {
			acked = append(acked, id)
		}
	}
	if len(acked) < killAfter {
		child.Wait()
		return fmt.Errorf("session 1 stopped after %d writes", len(acked))
	}
	if err := child.Process.Kill(); err != nil { // SIGKILL: no cleanup, no flush, no close
		return err
	}
	go io.Copy(io.Discard, pipe) // drain whatever it printed before dying
	child.Wait()
	say("  KILLED with SIGKILL (pid %d) after %d acknowledged observations", child.Process.Pid, len(acked))
	say("")

	// --- Session 2: a new process opening the same directory ----------------
	started := time.Now()
	eng, err := open(dir)
	if err != nil {
		return err
	}
	defer eng.Close()
	ns := eng.Namespace("release-agent")
	now, err := ns.Read(engine.AsOf{})
	if err != nil {
		return err
	}
	stats, err := now.Stats()
	if err != nil {
		return err
	}
	say("Session 2  (reopened the data directory in %s)", time.Since(started).Round(time.Millisecond))

	missing := 0
	for _, id := range acked {
		if _, err := now.GetEvent(id); err != nil {
			if engine.CodeOf(err) != engine.CodeNotFound {
				return err
			}
			missing++
		}
	}
	say("  acknowledged writes found: %d of %d", len(acked)-missing, len(acked))
	if extra := stats.Events - 1 - len(acked); extra > 0 {
		say("  (plus %d written but not yet acknowledged when the kill came; kept, nothing lost)", extra)
	}
	if missing > 0 {
		return fmt.Errorf("%d acknowledged writes are missing", missing)
	}

	// The new session knows nothing; it asks Holdfast what it needs.
	bundle, err := now.Context(ctx, engine.ContextQuery{
		Query:      "deploy release to payments service",
		Collection: "tasks", Keys: []string{"release-4.3"},
		MemoryLimit: 3,
	})
	if err != nil {
		return err
	}
	say("")
	say("  context_get(\"deploy release to payments service\") returned:")
	for _, m := range bundle.Memories {
		say("    memory: %s", m.Content)
	}
	if len(bundle.State) != 1 {
		return fmt.Errorf("the plan is missing: %d state documents", len(bundle.State))
	}
	var plan struct {
		Next    string `json:"next"`
		Attempt int    `json:"attempt"`
	}
	if err := json.Unmarshal(bundle.State[0].Value, &plan); err != nil {
		return err
	}
	say("    plan:   next step = %q (version %d)", plan.Next, bundle.State[0].Version)

	// Resume: record the restart safely. if_version makes this fail instead
	// of clobbering the plan if another session updated it in the meantime.
	version := bundle.State[0].Version
	resumed, err := ns.PutState(ctx, engine.StatePut{
		Collection: "tasks", Key: "release-4.3", Merge: true, IfVersion: &version,
		Value: json.RawMessage(fmt.Sprintf(`{"attempt": %d, "resumed_after_crash": true}`, plan.Attempt+1)),
	})
	if err != nil {
		return err
	}
	say("")
	say("  resumed at %q, attempt %d (plan is now version %d)", plan.Next, plan.Attempt+1, resumed.Version)

	// Time travel: the plan as it was before session 2 touched it.
	before, err := ns.Read(engine.AsOf{Seq: &bundle.State[0].Seq})
	if err != nil {
		return err
	}
	old, err := before.GetState("tasks", "release-4.3")
	if err != nil {
		return err
	}
	if old.Version != version {
		return errors.New("time travel returned the wrong version")
	}
	say("  as_of before the resume, the plan was still version %d: nothing is overwritten in place", old.Version)
	say("")
	say("Every write Holdfast acknowledged survived a kill -9. That is the whole point.")
	return nil
}
