// An agent's memory loop on Holdfast, with the TypeScript client.
//
//   docker compose up -d                      # or: go run ./cmd/holdfast serve
//   node examples/typescript/agent_memory.ts  # Node 22.18 or newer runs TypeScript as it is
//
// The twin of examples/python/agent_memory.py. The script plays an agent through two
// conversations, and what it learns in the first is there at the start of the second:
//
//   when a task starts       contextGet({ query: what you are about to do })
//   while working            eventAppend for actions worth a trail
//                            statePut / stateGet (or updateState) for plans and progress
//   when you learn something memoryAdd(one self-contained statement)
//   when a memory is wrong   memoryUpdate, never a contradicting memoryAdd
//
// In your own project the import is `from "holdfast-sdk"` (see sdk/typescript); here it is the copy in
// this repository. Every operation is a method (memory_add is memoryAdd) taking the JSON
// arguments as one object and returning a typed result: memoryAdd resolves to { memory },
// stateGet to { document }, so the compiler catches a result read at the wrong level.
//
// Settings: HOLDFAST_URL (default http://localhost:4653), HOLDFAST_API_KEY, and HOLDFAST_KEEP=1
// to keep the example's namespace instead of deleting it. The script checks what the server
// answers and exits non-zero if anything is not as described here.

import { randomUUID } from "node:crypto";

import { Holdfast, HoldfastError } from "../../sdk/typescript/src/index.ts";

type Plan = { steps: string[]; done: string[] };

function check(condition: boolean, what: string): void {
  if (!condition) {
    console.error(`FAILED: ${what}`);
    process.exit(1);
  }
}

/** The agent sets up a staging environment and learns a few things. */
async function firstConversation(hf: Holdfast): Promise<{ preferenceId: string; seq: number }> {
  const session = "conversation-1";

  // A task starts by loading context. Nothing is known yet.
  const context = await hf.contextGet({ query: "set up the staging environment", session });
  console.log(`conversation 1 starts with ${context.memories.length} memories`);
  check(context.memories.length === 0, "a new namespace should hold no memories");

  // Keep the plan in state: it has a current value, and it changes.
  // updateState reads, changes and writes back with compare-and-swap.
  await hf.updateState<Plan>("plans", "staging-setup", () => ({ steps: ["database", "secrets", "deploy"], done: [] }));

  // Record actions as events. An id of your choosing makes a retry safe:
  // sending the same event again is refused instead of stored twice.
  const toolCall = {
    type: "tool_call", session, tool: "shell", status: "ok", duration_ms: 840,
    payload: { command: "terraform apply", output: "created database pg-stage-2" },
    id: `evt-${session}-terraform`,
  };
  await hf.eventAppend(toolCall);
  try {
    await hf.eventAppend(toolCall); // a retry after a timeout, say
    check(false, "appending the same event id twice should be refused");
  } catch (error) {
    check(error instanceof HoldfastError && error.code === "already_exists", `expected already_exists, got ${String(error)}`);
  }

  const plan = await hf.updateState<Plan>("plans", "staging-setup", (plan) => ({ ...plan!, done: [...plan!.done, "database"] }));
  check(plan.version === 2 && (plan.value as Plan).done.join() === "database", "the plan should be at version 2 with one step done");

  // Remember what is worth keeping: one statement that stands on its own,
  // linked to what it is about. Entities are created on first mention.
  await hf.memoryAdd({
    kind: "fact", content: "The staging database is pg-stage-2 and is reset every Sunday night.",
    entities: [{ type: "project", name: "Atlas" }], metadata: { project: "atlas" },
  });
  const { memory: preference } = await hf.memoryAdd({
    kind: "preference", content: "Ada prefers TypeScript for new services.", entities: [{ type: "person", name: "Ada" }],
  });

  // End the task with a summary of what was done and decided.
  const { memory: summary } = await hf.memoryAdd({
    kind: "summary", source: session,
    content: "Staging setup for Atlas: the database is created; secrets and the first deploy are still to do.",
    entities: [{ type: "project", name: "Atlas" }],
  });
  check(preference.id.startsWith("mem_") && summary.seq > preference.seq, "memories should get IDs and increasing seqs");
  console.log("conversation 1 stored 3 memories, 1 event and a plan");
  return { preferenceId: preference.id, seq: summary.seq };
}

/** A new conversation, days later. The agent starts from what it knows. */
async function secondConversation(hf: Holdfast, preferenceId: string): Promise<void> {
  const session = "conversation-2";

  const context = await hf.contextGet({
    query: "which database does staging use, and what is left to do?", session, collection: "plans", keys: ["staging-setup"],
  });
  const recalled = context.memories.map((m) => m.content);
  console.log(`conversation 2 starts with ${recalled.length} memories; the most relevant:`);
  console.log(`    ${recalled[0]}`);
  check(recalled.some((text) => text.includes("pg-stage-2")), "the staging database should be recalled");
  const plan = context.state[0]?.value as Plan;
  check(plan.done.join() === "database", "the plan should show the database step as done");
  console.log(`    plan: done ${plan.done}, remaining ${plan.steps.filter((s) => !plan.done.includes(s))}`);

  // The names in a context bundle resolve to entities, so IDs read as names.
  check(context.entities.some((e) => e.name === "Atlas"), "the Atlas project should be among the context's entities");

  // Ada turns out to prefer something else for services. Correct the memory;
  // adding a second one that contradicts it would leave both to be recalled.
  await hf.memoryUpdate({ id: preferenceId, content: "Ada prefers TypeScript for front ends and Go for new services." });
  const found = await hf.memorySearch({ query: "what language for a new service?", entity: { type: "person", name: "ada" }, limit: 5 });
  check(found.memories.length === 1, "there should be exactly one memory about Ada");
  check(found.memories[0]!.content.includes("Go for new services"), "the corrected memory should be found");
  console.log(`    corrected: ${found.memories[0]!.content}`);
}

/** Debugging an agent: read the namespace as it was at an earlier write. */
async function whatDidItKnow(hf: Holdfast, seq: number): Promise<void> {
  const then = await hf.memorySearch({
    query: "what language does Ada prefer?", entity: { type: "person", name: "Ada" }, as_of_seq: seq, limit: 1,
  });
  check(then.memories[0]?.content.includes("TypeScript for new services") ?? false,
    "time travel should return the memory as it was before the correction");
  console.log(`as of seq ${seq}, the agent still believed: ${then.memories[0]!.content}`);
}

async function main(): Promise<void> {
  // A namespace of its own, so the example never touches other data.
  // The URL and API key come from HOLDFAST_URL and HOLDFAST_API_KEY.
  const namespace = `example-agent-${randomUUID().slice(0, 8)}`;
  const hf = new Holdfast({ namespace });
  try {
    await hf.namespaceList();
  } catch (error) {
    console.error(`No Holdfast server at ${hf.url} (${(error as Error).message}). Start one with: docker compose up -d`);
    process.exit(1);
  }

  try {
    const { preferenceId, seq } = await firstConversation(hf);
    await secondConversation(hf, preferenceId);
    await whatDidItKnow(hf, seq);
  } finally {
    if (process.env.HOLDFAST_KEEP) {
      console.log(`kept namespace ${namespace}; look around with: holdfast namespace_stats --namespace ${namespace}`);
    } else {
      await hf.namespaceDelete({ namespace, confirm: namespace });
    }
  }
  console.log("All checks passed.");
}

await main();
