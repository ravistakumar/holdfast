// Command embedded shows Holdfast used as a Go library: no server, no
// network, one data directory.
//
//	go run ./examples/embedded
//
// The engine package is the storage engine that the server wraps. Everything
// the HTTP API offers is a method here, with the same types, so code written
// against one moves to the other with little change (see the client package
// for the same calls over HTTP).
//
// One process can have a data directory open at a time. If several programs
// need the same data, run "holdfast serve" and have them use the client.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"github.com/ravistakumar/holdfast/embed"
	"github.com/ravistakumar/holdfast/engine"
)

func main() {
	if err := example(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// example runs the tour in a temporary directory and removes it afterwards.
func example() error {
	dir, err := os.MkdirTemp("", "holdfast-example-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	return run(context.Background(), dir, os.Stdout)
}

func run(ctx context.Context, dir string, out io.Writer) error {
	// The built-in hashing embedder needs no model and no network, which
	// makes search work out of the box. For recall by meaning, pass an
	// embed.NewOpenAI(...) for any OpenAI-compatible embeddings API instead.
	open := func() (*engine.Engine, error) {
		return engine.Open(engine.Options{Dir: dir, Embedder: embed.NewHash(0)})
	}
	eng, err := open()
	if err != nil {
		return err
	}
	// eng is reopened below; close whichever engine is current on the way out.
	defer func() { eng.Close() }()

	// A namespace is an isolated memory: one per agent, user or project. It
	// comes into existence with its first write.
	ns := eng.Namespace("support-agent")

	// 1. Memories: statements to recall later, found by meaning and keywords.
	//    Entities are created on first mention.
	_, err = ns.AddMemories(ctx, []engine.MemoryInput{
		{
			Content:  "The staging database is pg-stage-2 and is reset every Sunday night.",
			Kind:     "fact",
			Metadata: map[string]any{"project": "atlas"},
			Entities: []engine.EntityRef{{Type: "project", Name: "Atlas"}},
		},
		{
			Content:  "Ada prefers Go over TypeScript for new services.",
			Kind:     "preference",
			Entities: []engine.EntityRef{{Type: "person", Name: "Ada"}},
		},
	})
	if err != nil {
		return err
	}

	// Reads go through a Reader. The zero AsOf reads the present, and such a
	// reader can be kept and reused: it always sees the latest writes.
	now, err := ns.Read(engine.AsOf{})
	if err != nil {
		return err
	}
	found, err := now.SearchMemories(ctx, engine.MemoryQuery{Query: "which database does staging use?", Limit: 1})
	if err != nil {
		return err
	}
	if len(found.Memories) == 0 {
		return fmt.Errorf("search found nothing")
	}
	fmt.Fprintf(out, "recalled:    %s\n", found.Memories[0].Content)

	// 2. State: versioned JSON documents, read by key. if_version makes a
	//    read-modify-write safe when several writers share a document.
	plan, err := ns.PutState(ctx, engine.StatePut{
		Collection: "tasks", Key: "migration",
		Value: json.RawMessage(`{"status": "running", "step": 1}`),
	})
	if err != nil {
		return err
	}
	next, err := ns.PutState(ctx, engine.StatePut{
		Collection: "tasks", Key: "migration",
		Value: json.RawMessage(`{"step": 2}`), Merge: true, // change one key, keep the rest
		IfVersion: &plan.Version,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "state:       %s (version %d)\n", next.Value, next.Version)

	// A writer still holding the old version loses, and is told so. Errors
	// carry a stable code to branch on.
	_, err = ns.PutState(ctx, engine.StatePut{
		Collection: "tasks", Key: "migration",
		Value: json.RawMessage(`{"step": 99}`), IfVersion: &plan.Version,
	})
	if engine.CodeOf(err) != engine.CodeVersionConflict {
		return fmt.Errorf("expected a version conflict, got: %v", err)
	}
	fmt.Fprintf(out, "stale write: refused (%s)\n", engine.CodeOf(err))

	// 3. Events: an append-only record of what happened.
	took := int64(412)
	if _, err = ns.AppendEvent(ctx, engine.EventInput{
		Type: "tool_call", Session: "run-1", Tool: "sql", Status: "ok", DurationMS: &took,
		Payload:  json.RawMessage(`{"statement": "ALTER TABLE orders ADD COLUMN region text"}`),
		Entities: []engine.EntityRef{{Type: "project", Name: "Atlas"}},
	}); err != nil {
		return err
	}

	// 4. Context: what an agent needs to pick up a task, in one call and
	//    read at one consistent point of the namespace's history.
	bundle, err := now.Context(ctx, engine.ContextQuery{
		Query: "continue the database migration", Session: "run-1",
		Collection: "tasks", Keys: []string{"migration"},
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "context:     %d memories, %d events, %d state documents, %d entities (at seq %d)\n",
		len(bundle.Memories), len(bundle.Events), len(bundle.State), len(bundle.Entities), bundle.Seq)

	// 5. Time travel: every record carries the sequence number of the write
	//    that produced it, and any read can be made as of an earlier one.
	then, err := ns.Read(engine.AsOf{Seq: &plan.Seq})
	if err != nil {
		return err
	}
	before, err := then.GetState("tasks", "migration")
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "as of seq %d: %s\n", plan.Seq, before.Value)

	// 6. Durability: everything above is in an append-only log on disk.
	//    Closing and reopening rebuilds the same state from it.
	if err := eng.Close(); err != nil {
		return err
	}
	if eng, err = open(); err != nil {
		return err
	}
	reopened, err := eng.Namespace("support-agent").Read(engine.AsOf{})
	if err != nil {
		return err
	}
	stats, err := reopened.Stats()
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "after reopen: %d memories, %d state documents, %d events, %d entities\n",
		stats.Memories, stats.StateDocs, stats.Events, stats.Entities)
	return nil
}
