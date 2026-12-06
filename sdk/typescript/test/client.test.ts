// Tests of the TypeScript client against a running Holdfast server.
//
//   HOLDFAST_URL=http://127.0.0.1:4653 npm test
//
// `make e2e` runs these against the server it starts. Each test works in a namespace of its own
// and deletes it afterwards. Set HOLDFAST_API_KEY if the server needs one (an admin-level key:
// the tests delete namespaces and read the log). Without a reachable server the live tests fail.

import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import { describe, test } from "node:test";

import { Holdfast, HoldfastError, type Memory, type StateDoc } from "../src/index.ts";

const newNamespace = () => `sdk-ts-${randomUUID().slice(0, 10)}`;

/** Runs fn with a client on a fresh namespace, and deletes the namespace afterwards. */
async function withNamespace(fn: (hf: Holdfast) => Promise<void>): Promise<void> {
  const namespace = newNamespace();
  const hf = new Holdfast({ namespace });
  try {
    await fn(hf);
  } finally {
    await hf.namespaceDelete({ namespace, confirm: namespace });
  }
}

async function rejectsWith(promise: Promise<unknown>, code: string): Promise<HoldfastError> {
  try {
    await promise;
  } catch (error) {
    assert.ok(error instanceof HoldfastError, `expected a HoldfastError, got ${String(error)}`);
    assert.equal(error.code, code, error.message);
    return error;
  }
  assert.fail(`expected ${code}, but the call succeeded`);
}

describe("against a server", () => {
  test("every server operation has a typed method", async () => {
    const hf = new Holdfast();
    const headers: Record<string, string> = {};
    if (process.env.HOLDFAST_API_KEY) headers.Authorization = `Bearer ${process.env.HOLDFAST_API_KEY}`;
    const response = await fetch(`${hf.url}/v1/operations`, { headers });
    const { operations } = (await response.json()) as { operations: { name: string }[] };
    assert.ok(operations.length >= 24);
    for (const { name } of operations) {
      const method = name.replace(/_([a-z])/g, (_, c: string) => c.toUpperCase());
      assert.equal(typeof (hf as unknown as Record<string, unknown>)[method], "function", `no method ${method}; run make sdk`);
    }
  });

  test("memory", () =>
    withNamespace(async (hf) => {
      const { memory } = await hf.memoryAdd({
        content: "Ada prefers TypeScript for new services.",
        kind: "preference",
        metadata: { team: "platform" },
        entities: [{ type: "person", name: "Ada" }],
      });
      const typed: Memory = memory;
      assert.match(typed.id, /^mem_/);
      assert.deepEqual(memory.metadata, { team: "platform" });
      assert.equal(memory.entities?.length, 1);

      const found = await hf.memorySearch({ query: "which language does Ada like?", limit: 3 });
      assert.deepEqual(found.memories.map((m) => m.id), [memory.id]);
      assert.ok(found.memories[0]!.score > 0);

      const byEntity = await hf.memorySearch({ entity: { type: "person", name: "ada" } });
      assert.equal(byEntity.memories.length, 1);

      assert.equal((await hf.memoryGet({ id: memory.id })).memory.content, memory.content);
      const updated = (await hf.memoryUpdate({ id: memory.id, content: "Ada prefers Go for new services." })).memory;
      assert.equal(updated.id, memory.id);
      assert.ok(updated.seq > memory.seq);

      // Time travel, by seq and by time (a Date is accepted for a timestamp).
      const then = (await hf.memoryGet({ id: memory.id, as_of_seq: memory.seq })).memory;
      assert.equal(then.content, "Ada prefers TypeScript for new services.");
      const before = await hf.memorySearch({ as_of: new Date(Date.now() - 86_400_000) });
      assert.deepEqual(before.memories, []);

      assert.equal((await hf.memoryDelete({ id: memory.id })).deleted, true);
      assert.equal((await hf.memoryDelete({ id: memory.id })).deleted, false);
      const error = await rejectsWith(hf.memoryGet({ id: memory.id }), "not_found");
      assert.equal(error.status, 404);
    }));

  test("state", () =>
    withNamespace(async (hf) => {
      const { document } = await hf.statePut({ collection: "plans", key: "p1", value: { steps: ["a", "b"], done: [] } });
      const typed: StateDoc = document;
      assert.deepEqual([typed.collection, typed.key, typed.version], ["plans", "p1", 1]);
      const merged = await hf.statePut({ collection: "plans", key: "p1", value: { done: ["a"] }, merge: true, if_version: 1 });
      assert.deepEqual(merged.document.value, { steps: ["a", "b"], done: ["a"] });
      await rejectsWith(hf.statePut({ collection: "plans", key: "p1", value: {}, if_version: 1 }), "version_conflict");

      await hf.statePut({ collection: "plans", key: "p2", value: { status: "open" } });
      const open = await hf.stateList({ collection: "plans", filter: { status: "open" } });
      assert.deepEqual(open.documents.map((d) => d.key), ["p2"]);
      const history = await hf.stateHistory({ collection: "plans", key: "p1" });
      assert.deepEqual(history.versions.map((v) => v.version), [2, 1]);
      assert.equal((await hf.stateDelete({ collection: "plans", key: "p2" })).deleted, true);
      assert.equal((await hf.stateHistory({ collection: "plans", key: "p2" })).versions[0]!.deleted, true);
    }));

  test("updateState retries on a conflict", () =>
    withNamespace(async (hf) => {
      const seen: unknown[] = [];
      type Plan = { steps: string[]; done?: boolean };
      const doc = await hf.updateState<Plan>("plans", "cas", async (plan) => {
        seen.push(plan);
        if (seen.length === 1) {
          // Someone else writes between our read and our write.
          await hf.statePut({ collection: "plans", key: "cas", value: { steps: ["theirs"] } });
        }
        return { steps: [...(plan?.steps ?? []), "ours"] };
      });
      assert.deepEqual(doc.value, { steps: ["theirs", "ours"] });
      assert.deepEqual(seen, [undefined, { steps: ["theirs"] }]);
      const again = await hf.updateState<Plan>("plans", "cas", (plan) => ({ ...plan!, done: true }));
      assert.equal(again.version, 3);
    }));

  test("events", () =>
    withNamespace(async (hf) => {
      const first = (await hf.eventAppend({ type: "message", actor: "user", session: "s1", payload: { text: "hello" } })).event;
      assert.match(first.id, /^evt_/);
      const call = (
        await hf.eventAppend({ type: "tool_call", session: "s1", tool: "shell", status: "ok", duration_ms: 12, parent_id: first.id, id: "evt-retry-safe" })
      ).event;
      assert.equal(call.duration_ms, 12);
      await rejectsWith(hf.eventAppend({ type: "tool_call", session: "s1", id: "evt-retry-safe" }), "already_exists");
      const listed = await hf.eventList({ session: "s1" });
      assert.deepEqual(listed.events.map((e) => e.id), [call.id, first.id]);
      assert.deepEqual((await hf.eventGet({ id: first.id })).event.payload, { text: "hello" });
    }));

  test("entities", () =>
    withNamespace(async (hf) => {
      const resolved = await hf.entityResolve({ type: "org", name: "ACME Inc." });
      assert.equal(resolved.created, true);
      const acme = resolved.entity!;
      assert.equal((await hf.entityResolve({ type: "org", name: "acme inc" })).entity?.id, acme.id);
      assert.equal((await hf.entityGet({ type: "org", name: "ACME Inc." })).entity.id, acme.id);
      const dup = (await hf.entityResolve({ type: "org", name: "Acme Corporation" })).entity!;
      const renamed = (await hf.entityUpdate({ id: dup.id, add_aliases: ["ACME Corp"] })).entity;
      assert.ok(renamed.aliases?.includes("ACME Corp"));
      const merged = await hf.entityMerge({ from: dup.id, into: acme.id });
      assert.equal(merged.entity.id, acme.id);
      assert.ok(merged.entity.merged_from?.includes(dup.id));
      assert.equal((await hf.entityGet({ id: dup.id })).entity.id, acme.id);
      assert.deepEqual((await hf.entityList({ type: "org" })).entities.map((e) => e.id), [acme.id]);
    }));

  test("context, namespaces and the log", () =>
    withNamespace(async (hf) => {
      await hf.memoryAdd({ content: "The staging database is pg-stage-2.", entities: [{ type: "project", name: "Atlas" }] });
      await hf.statePut({ collection: "plans", key: "ctx", value: { done: ["database"] } });
      await hf.eventAppend({ type: "action", session: "ctx-session" });
      const context = await hf.contextGet({ query: "which database does staging use?", session: "ctx-session", collection: "plans", keys: ["ctx"] });
      assert.match(context.memories[0]!.content, /pg-stage-2/);
      assert.deepEqual(context.state[0]!.value, { done: ["database"] });
      assert.deepEqual(context.entities.map((e) => e.name), ["Atlas"]);
      assert.equal(context.events.length, 1);

      const stats = await hf.namespaceStats();
      assert.equal(stats.exists, true);
      assert.equal(stats.name, hf.namespace);
      const listed = await hf.namespaceList();
      assert.ok(listed.namespaces.some((n) => n.name === hf.namespace));
      assert.ok((await hf.namespaceReembed()).reembedded >= 0);
      const page = await hf.logRead({ limit: 2 });
      assert.deepEqual(page.records.map((r) => r.seq), [1, 2]);
      assert.equal((await hf.logRead({ after_seq: page.next_after_seq, limit: 1 })).records[0]!.seq, 3);
    }));

  test("the client namespace applies and can be overridden", () =>
    withNamespace(async (hf) => {
      const other = newNamespace();
      try {
        await hf.statePut({ key: "where", value: "client namespace" });
        await hf.statePut({ key: "where", value: "other namespace", namespace: other });
        assert.equal((await hf.stateGet({ key: "where" })).document.value, "client namespace");
        assert.equal((await hf.stateGet({ key: "where", namespace: other })).document.value, "other namespace");
      } finally {
        await hf.namespaceDelete({ namespace: other, confirm: other });
      }
    }));

  test("untyped calls and server errors", () =>
    withNamespace(async (hf) => {
      const error = await rejectsWith(hf.call("memory_search", { qurey: "typo" }), "invalid_argument");
      assert.match(error.message, /query/);
      assert.ok("valid_fields" in error.details);
      await rejectsWith(hf.call("no_such_operation"), "unknown_operation");
    }));
});

describe("offline", () => {
  test("defaults come from the environment", () => {
    const saved = { url: process.env.HOLDFAST_URL, key: process.env.HOLDFAST_API_KEY };
    try {
      process.env.HOLDFAST_URL = "http://example.invalid:1/";
      const hf = new Holdfast();
      assert.equal(hf.url, "http://example.invalid:1");
      assert.equal(hf.namespace, undefined);
      assert.equal(new Holdfast({ url: "http://other:2" }).url, "http://other:2");
    } finally {
      if (saved.url === undefined) delete process.env.HOLDFAST_URL;
      else process.env.HOLDFAST_URL = saved.url;
    }
  });

  test("an unreachable server is unavailable", async () => {
    const hf = new Holdfast({ url: "http://127.0.0.1:9", timeoutMs: 2000 });
    const error = await rejectsWith(hf.namespaceList(), "unavailable");
    assert.equal(error.status, undefined);
  });

  test("a redirect is refused and the key never follows it", async () => {
    const seen: RequestInit[] = [];
    const fake: typeof fetch = async (_input, init) => {
      seen.push(init!);
      if (init?.redirect !== "manual") {
        // What fetch does by default: follow the redirect, headers and all.
        return new Response(JSON.stringify({ namespaces: [], default: "default" }), { status: 200 });
      }
      return new Response(null, { status: 302, headers: { Location: "http://elsewhere.test/v1/namespace_list" } });
    };
    const hf = new Holdfast({ url: "http://holdfast.test", apiKey: "secret", fetch: fake });
    const error = await rejectsWith(hf.namespaceList(), "unavailable");
    assert.equal(error.status, 302);
    assert.match(error.message, /redirect/);
    assert.match(error.message, /http:\/\/elsewhere\.test\//);
    assert.equal(seen.length, 1);
  });

  test("the request is what the API documents", async () => {
    let seen: { url: string; init: RequestInit } | undefined;
    const fake: typeof fetch = async (input, init) => {
      seen = { url: String(input), init: init! };
      return new Response(JSON.stringify({ memory: { id: "mem_1", content: "x", created_at: "", updated_at: "", seq: 1 } }), { status: 200 });
    };
    const hf = new Holdfast({ url: "http://h:1", namespace: "ns", apiKey: "secret", fetch: fake });
    const { memory } = await hf.memoryAdd({ content: "x", kind: undefined });
    assert.equal(memory.id, "mem_1");
    assert.equal(seen?.url, "http://h:1/v1/memory_add");
    assert.equal(seen?.init.method, "POST");
    assert.deepEqual(JSON.parse(String(seen?.init.body)), { content: "x", namespace: "ns" });
    assert.equal((seen?.init.headers as Record<string, string>).Authorization, "Bearer secret");

    // namespace_delete requires its namespace: the client never fills it in.
    await hf.namespaceDelete({ namespace: "other", confirm: "other" });
    assert.deepEqual(JSON.parse(String(seen?.init.body)), { namespace: "other", confirm: "other" });
  });
});
