#!/usr/bin/env python3
"""An agent's memory loop on Holdfast, with the Python client.

    docker compose up -d                      # or: go run ./cmd/holdfast serve
    python3 examples/python/agent_memory.py

The script plays an agent through two conversations. What it learns in the
first is there at the start of the second, which is the whole point:

    when a task starts      context_get(query = what you are about to do)
    while working           event_append for actions worth a trail
                            state_put / state_get for plans and progress
    when you learn something memory_add(one self-contained statement)
    when a memory is wrong  memory_update, never a contradicting memory_add

It uses the client in sdk/python (`pip install ./sdk/python`; run from a
clone, the script finds it without installing). Every operation is a method
of the same name returning a typed result: memory_add returns a result whose
.memory is the stored Memory, state_get one whose .document is a StateDoc.

Settings: HOLDFAST_URL (default http://localhost:4653), HOLDFAST_API_KEY, and
HOLDFAST_KEEP=1 to keep the example's namespace instead of deleting it.
The script checks what the server answers and exits non-zero if anything is
not as described here.
"""

import os
import sys
import uuid
from typing import Tuple

try:
    from holdfast import Holdfast, HoldfastError
except ImportError:  # not installed: use the copy in this repository
    sys.path.insert(0, os.path.join(os.path.dirname(os.path.abspath(__file__)), "..", "..", "sdk", "python"))
    from holdfast import Holdfast, HoldfastError


def check(condition: bool, what: str) -> None:
    if not condition:
        print(f"FAILED: {what}", file=sys.stderr)
        sys.exit(1)


def first_conversation(hf: Holdfast) -> Tuple[str, int]:
    """The agent sets up a staging environment and learns a few things."""
    session = "conversation-1"

    # A task starts by loading context. Nothing is known yet.
    context = hf.context_get(query="set up the staging environment", session=session)
    print(f"conversation 1 starts with {len(context.memories)} memories")
    check(context.memories == [], "a new namespace should hold no memories")

    # Keep the plan in state: it has a current value, and it changes.
    # update_state reads, changes and writes back with compare-and-swap.
    hf.update_state("plans", "staging-setup", lambda _: {"steps": ["database", "secrets", "deploy"], "done": []})

    # Record actions as events. An id of your choosing makes a retry safe:
    # sending the same event again is refused instead of stored twice.
    def record_tool_call() -> None:
        hf.event_append(type="tool_call", session=session, tool="shell", status="ok", duration_ms=840,
                        payload={"command": "terraform apply", "output": "created database pg-stage-2"},
                        id=f"evt-{session}-terraform")

    record_tool_call()
    try:
        record_tool_call()  # a retry after a timeout, say
        check(False, "appending the same event id twice should be refused")
    except HoldfastError as error:
        check(error.code == "already_exists", f"expected already_exists, got {error.code}")

    plan = hf.update_state("plans", "staging-setup", lambda plan: {**plan, "done": plan["done"] + ["database"]})
    check(plan.version == 2 and plan.value["done"] == ["database"], "the plan should be at version 2 with one step done")

    # Remember what is worth keeping: one statement that stands on its own,
    # linked to what it is about. Entities are created on first mention.
    hf.memory_add(kind="fact", content="The staging database is pg-stage-2 and is reset every Sunday night.",
                  entities=[{"type": "project", "name": "Atlas"}], metadata={"project": "atlas"})
    preference = hf.memory_add(kind="preference", content="Ada prefers TypeScript for new services.",
                               entities=[{"type": "person", "name": "Ada"}]).memory

    # End the task with a summary of what was done and decided.
    summary = hf.memory_add(kind="summary", source=session,
                            content="Staging setup for Atlas: the database is created; secrets and the first deploy are still to do.",
                            entities=[{"type": "project", "name": "Atlas"}]).memory
    check(preference.id.startswith("mem_") and summary.seq > preference.seq, "memories should get IDs and increasing seqs")
    print("conversation 1 stored 3 memories, 1 event and a plan")
    return preference.id, summary.seq


def second_conversation(hf: Holdfast, preference_id: str) -> None:
    """A new conversation, days later. The agent starts from what it knows."""
    session = "conversation-2"

    context = hf.context_get(query="which database does staging use, and what is left to do?",
                             session=session, collection="plans", keys=["staging-setup"])
    recalled = [m.content for m in context.memories]
    print(f"conversation 2 starts with {len(recalled)} memories; the most relevant:")
    print(f"    {recalled[0]}")
    check(any("pg-stage-2" in text for text in recalled), "the staging database should be recalled")
    plan = context.state[0].value
    check(plan["done"] == ["database"], "the plan should show the database step as done")
    print(f"    plan: done {plan['done']}, remaining {[s for s in plan['steps'] if s not in plan['done']]}")

    # The names in a context bundle resolve to entities, so IDs read as names.
    names = sorted(entity.name for entity in context.entities)
    check("Atlas" in names, "the Atlas project should be among the context's entities")

    # Ada turns out to prefer something else for services. Correct the memory;
    # adding a second one that contradicts it would leave both to be recalled.
    hf.memory_update(id=preference_id, content="Ada prefers TypeScript for front ends and Go for new services.")
    found = hf.memory_search(query="what language for a new service?", entity={"type": "person", "name": "ada"}, limit=5)
    check(len(found.memories) == 1, "there should be exactly one memory about Ada")
    check("Go for new services" in found.memories[0].content, "the corrected memory should be found")
    print(f"    corrected: {found.memories[0].content}")


def what_did_it_know(hf: Holdfast, seq: int) -> None:
    """Debugging an agent: read the namespace as it was at an earlier write."""
    then = hf.memory_search(query="what language does Ada prefer?", entity={"type": "person", "name": "Ada"},
                            as_of_seq=seq, limit=1)
    check("TypeScript for new services" in then.memories[0].content,
          "time travel should return the memory as it was before the correction")
    print(f"as of seq {seq}, the agent still believed: {then.memories[0].content}")


def main() -> None:
    # A namespace of its own, so the example never touches other data.
    # The URL and API key come from HOLDFAST_URL and HOLDFAST_API_KEY.
    namespace = f"example-agent-{uuid.uuid4().hex[:8]}"
    hf = Holdfast(namespace=namespace)
    try:
        hf.namespace_list()
    except HoldfastError as error:
        sys.exit(f"No Holdfast server at {hf.url} ({error.message}). Start one with: docker compose up -d")

    try:
        preference_id, seq = first_conversation(hf)
        second_conversation(hf, preference_id)
        what_did_it_know(hf, seq)
    finally:
        if os.environ.get("HOLDFAST_KEEP"):
            print(f"kept namespace {namespace}; look around with: holdfast namespace_stats --namespace {namespace}")
        else:
            hf.namespace_delete(namespace=namespace, confirm=namespace)
    print("All checks passed.")


if __name__ == "__main__":
    main()
