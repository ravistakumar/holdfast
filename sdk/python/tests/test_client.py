"""Tests of the Python client against a running Holdfast server.

    HOLDFAST_URL=http://127.0.0.1:4653 python3 -m unittest discover -s tests -v

`make e2e` runs these against the server it starts. Each test works in a
namespace of its own and deletes it afterwards. Set HOLDFAST_API_KEY if
the server needs one (an admin-level key: the tests delete namespaces and
read the log).
"""

import email.message
import io
import json
import os
import sys
import unittest
import urllib.request
import urllib.response
import uuid
from datetime import datetime, timedelta, timezone
from typing import Any, List

sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))

from holdfast import (  # noqa: E402
    Entity,
    Holdfast,
    HoldfastError,
    Memory,
    MemoryAddResult,
    StateDoc,
)


def new_namespace() -> str:
    return f"sdk-python-{uuid.uuid4().hex[:10]}"


class LiveTest(unittest.TestCase):
    """Each test runs in a fresh namespace, deleted afterwards."""

    hf: Holdfast

    @classmethod
    def setUpClass(cls) -> None:
        try:
            Holdfast().namespace_list()
        except HoldfastError as error:
            raise unittest.SkipTest(f"no Holdfast server ({error}); set HOLDFAST_URL") from None

    def setUp(self) -> None:
        self.hf = Holdfast(namespace=new_namespace())

    def tearDown(self) -> None:
        ns = self.hf.namespace
        assert ns is not None
        self.hf.namespace_delete(namespace=ns, confirm=ns)


class TestEveryOperation(LiveTest):
    def test_every_server_operation_has_a_typed_method(self) -> None:
        request = urllib.request.Request(f"{self.hf.url}/v1/operations")
        if self.hf.api_key:
            request.add_header("Authorization", f"Bearer {self.hf.api_key}")
        with urllib.request.urlopen(request, timeout=10) as response:
            listed = json.load(response)["operations"]
        names = [op["name"] for op in listed]
        self.assertGreaterEqual(len(names), 24)
        for name in names:
            with self.subTest(operation=name):
                self.assertTrue(callable(getattr(self.hf, name, None)), f"Holdfast has no method {name}; run make sdk")

    def test_memory(self) -> None:
        hf = self.hf
        added = hf.memory_add(
            content="Ada prefers TypeScript for new services.",
            kind="preference",
            metadata={"team": "platform"},
            entities=[{"type": "person", "name": "Ada"}],
        )
        self.assertIsInstance(added, MemoryAddResult)
        memory = added.memory
        self.assertIsInstance(memory, Memory)
        self.assertTrue(memory.id.startswith("mem_"))
        self.assertEqual(memory.kind, "preference")
        self.assertEqual(memory.metadata, {"team": "platform"})
        self.assertEqual(len(memory.entities), 1)
        self.assertEqual(memory.embedding, [])

        found = hf.memory_search(query="which language does Ada like?", limit=3)
        self.assertEqual([m.id for m in found.memories], [memory.id])
        self.assertGreater(found.memories[0].score, 0)
        self.assertIn(found.mode, ("hybrid", "vector", "text", "recent"))

        by_entity = hf.memory_search(entity={"type": "person", "name": "ada"})
        self.assertEqual(len(by_entity.memories), 1)

        got = hf.memory_get(id=memory.id, include_embedding=True).memory
        self.assertEqual(got.content, memory.content)

        updated = hf.memory_update(id=memory.id, content="Ada prefers Go for new services.").memory
        self.assertEqual(updated.id, memory.id)
        self.assertGreater(updated.seq, memory.seq)

        # Time travel: the memory as it was before the update, by seq and by time.
        then = hf.memory_get(id=memory.id, as_of_seq=memory.seq).memory
        self.assertEqual(then.content, "Ada prefers TypeScript for new services.")
        before = hf.memory_search(as_of=datetime.now(timezone.utc) - timedelta(days=1))
        self.assertEqual(before.memories, [])

        self.assertTrue(hf.memory_delete(id=memory.id).deleted)
        self.assertFalse(hf.memory_delete(id=memory.id).deleted)
        with self.assertRaises(HoldfastError) as caught:
            hf.memory_get(id=memory.id)
        self.assertEqual(caught.exception.code, "not_found")
        self.assertEqual(caught.exception.status, 404)

    def test_state(self) -> None:
        hf = self.hf
        doc = hf.state_put(collection="plans", key="p1", value={"steps": ["a", "b"], "done": []}).document
        self.assertIsInstance(doc, StateDoc)
        self.assertEqual((doc.collection, doc.key, doc.version), ("plans", "p1", 1))
        self.assertEqual(hf.state_get(collection="plans", key="p1").document.value["steps"], ["a", "b"])

        merged = hf.state_put(collection="plans", key="p1", value={"done": ["a"]}, merge=True, if_version=1).document
        self.assertEqual(merged.value, {"steps": ["a", "b"], "done": ["a"]})

        with self.assertRaises(HoldfastError) as caught:
            hf.state_put(collection="plans", key="p1", value={}, if_version=1)
        self.assertEqual(caught.exception.code, "version_conflict")
        self.assertTrue(caught.exception.message)

        hf.state_put(collection="plans", key="p2", value={"status": "open"})
        page = hf.state_list(collection="plans", filter={"status": "open"})
        self.assertEqual([d.key for d in page.documents], ["p2"])
        self.assertEqual([d.key for d in hf.state_list(collection="plans", prefix="p").documents], ["p1", "p2"])

        history = hf.state_history(collection="plans", key="p1").versions
        self.assertEqual([v.version for v in history], [2, 1])

        self.assertTrue(hf.state_delete(collection="plans", key="p2").deleted)
        tombstone = hf.state_history(collection="plans", key="p2").versions[0]
        self.assertTrue(tombstone.deleted)

    def test_update_state_retries_on_conflict(self) -> None:
        hf = self.hf
        calls: List[Any] = []

        def add_step(plan: Any) -> Any:
            calls.append(plan)
            if len(calls) == 1:
                # Someone else writes between our read and our write.
                hf.state_put(collection="plans", key="cas", value={"steps": ["theirs"]})
            return {"steps": (plan or {"steps": []})["steps"] + ["ours"]}

        doc = hf.update_state("plans", "cas", add_step)
        self.assertEqual(doc.value, {"steps": ["theirs", "ours"]})
        self.assertEqual(calls, [None, {"steps": ["theirs"]}])
        doc = hf.update_state("plans", "cas", lambda plan: {**plan, "done": True})
        self.assertEqual(doc.version, 3)

    def test_events(self) -> None:
        hf = self.hf
        first = hf.event_append(type="message", actor="user", session="s1", payload={"text": "hello"}).event
        self.assertTrue(first.id.startswith("evt_"))
        call = hf.event_append(
            type="tool_call", session="s1", tool="shell", status="ok", duration_ms=12,
            parent_id=first.id, id="evt-retry-safe",
        ).event
        self.assertEqual(call.duration_ms, 12)
        with self.assertRaises(HoldfastError) as caught:
            hf.event_append(type="tool_call", session="s1", id="evt-retry-safe")
        self.assertEqual(caught.exception.code, "already_exists")

        listed = hf.event_list(session="s1")
        self.assertEqual([e.id for e in listed.events], [call.id, first.id])
        self.assertEqual(hf.event_get(id=first.id).event.payload, {"text": "hello"})

    def test_entities(self) -> None:
        hf = self.hf
        resolved = hf.entity_resolve(type="org", name="ACME Inc.")
        self.assertTrue(resolved.created)
        acme = resolved.entity
        assert isinstance(acme, Entity)
        again = hf.entity_resolve(type="org", name="acme inc").entity
        self.assertEqual(again.id if again else None, acme.id)
        self.assertEqual(hf.entity_get(type="org", name="ACME Inc.").entity.id, acme.id)

        dup = hf.entity_resolve(type="org", name="Acme Corporation").entity
        assert dup is not None
        renamed = hf.entity_update(id=dup.id, add_aliases=["ACME Corp"]).entity
        self.assertIn("ACME Corp", renamed.aliases)
        merged = hf.entity_merge(from_=dup.id, into=acme.id)
        self.assertEqual(merged.entity.id, acme.id)
        self.assertIn(dup.id, merged.entity.merged_from)
        self.assertEqual(hf.entity_get(id=dup.id).entity.id, acme.id)
        self.assertEqual([e.id for e in hf.entity_list(type="org").entities], [acme.id])

    def test_context_namespaces_and_log(self) -> None:
        hf = self.hf
        hf.memory_add(content="The staging database is pg-stage-2.", entities=[{"type": "project", "name": "Atlas"}])
        hf.state_put(collection="plans", key="ctx", value={"done": ["database"]})
        hf.event_append(type="action", session="ctx-session")
        context = hf.context_get(query="which database does staging use?", session="ctx-session",
                                 collection="plans", keys=["ctx"])
        self.assertIn("pg-stage-2", context.memories[0].content)
        self.assertEqual(context.state[0].value, {"done": ["database"]})
        self.assertEqual([e.name for e in context.entities], ["Atlas"])
        self.assertEqual(len(context.events), 1)

        stats = hf.namespace_stats()
        self.assertTrue(stats.exists)
        self.assertEqual(stats.name, hf.namespace)
        self.assertGreaterEqual(stats.memories, 1)
        listed = hf.namespace_list()
        self.assertIn(hf.namespace, [n.name for n in listed.namespaces])
        self.assertTrue(listed.default)

        reembedded = hf.namespace_reembed()
        self.assertGreaterEqual(reembedded.reembedded, 0)

        page = hf.log_read(limit=2)
        self.assertEqual([r.seq for r in page.records], [1, 2])
        self.assertEqual(hf.log_read(after_seq=page.next_after_seq, limit=1).records[0].seq, 3)


class TestClient(unittest.TestCase):
    def test_defaults_come_from_the_environment(self) -> None:
        saved = {k: os.environ.get(k) for k in ("HOLDFAST_URL", "HOLDFAST_API_KEY")}
        try:
            os.environ["HOLDFAST_URL"] = "http://example.invalid:1/"
            os.environ["HOLDFAST_API_KEY"] = "k"
            hf = Holdfast()
            self.assertEqual((hf.url, hf.api_key, hf.namespace), ("http://example.invalid:1", "k", None))
            self.assertEqual(Holdfast("http://other:2", api_key="").api_key, "")
        finally:
            for k, v in saved.items():
                if v is None:
                    os.environ.pop(k, None)
                else:
                    os.environ[k] = v

    def test_an_unreachable_server_is_unavailable(self) -> None:
        hf = Holdfast("http://127.0.0.1:9", timeout=2)
        with self.assertRaises(HoldfastError) as caught:
            hf.namespace_list()
        self.assertEqual(caught.exception.code, "unavailable")
        self.assertIsNone(caught.exception.status)

    def test_a_redirect_is_refused_and_the_key_never_follows_it(self) -> None:
        import holdfast.client as client

        seen = []

        class Redirecting(urllib.request.HTTPHandler):
            """Answers every request to holdfast.test with a 302 to another host."""

            def http_open(self, req):  # type: ignore[no-untyped-def]
                auth = req.get_header("Authorization") or req.unredirected_hdrs.get("Authorization")
                seen.append((req.host, auth))
                headers = email.message.Message()
                if req.host == "holdfast.test":
                    headers["Location"] = "http://elsewhere.test/v1/namespace_list"
                    response = urllib.response.addinfourl(io.BytesIO(b""), headers, req.full_url, 302)
                    response.msg = "Found"
                else:
                    headers["Content-Type"] = "application/json"
                    response = urllib.response.addinfourl(io.BytesIO(b'{"namespaces":[]}'), headers, req.full_url, 200)
                    response.msg = "OK"
                return response

        saved = client._OPENER
        client._OPENER = client._build_opener(Redirecting, urllib.request.ProxyHandler({}))
        try:
            hf = Holdfast("http://holdfast.test", api_key="secret")
            with self.assertRaises(HoldfastError) as caught:
                hf.namespace_list()
        finally:
            client._OPENER = saved
        self.assertEqual(seen, [("holdfast.test", "Bearer secret")])
        self.assertEqual(caught.exception.status, 302)
        self.assertIn("redirect", caught.exception.message)
        self.assertIn("http://elsewhere.test/", caught.exception.message)

    def test_naive_datetimes_are_refused(self) -> None:
        hf = Holdfast("http://127.0.0.1:9")
        with self.assertRaises(TypeError):
            hf.memory_search(as_of=datetime(2026, 1, 1))


class TestNamespaceDefault(LiveTest):
    def test_client_namespace_applies_and_can_be_overridden(self) -> None:
        other = new_namespace()
        try:
            self.hf.state_put(key="where", value="client namespace")
            self.hf.state_put(key="where", value="other namespace", namespace=other)
            self.assertEqual(self.hf.state_get(key="where").document.value, "client namespace")
            self.assertEqual(self.hf.state_get(key="where", namespace=other).document.value, "other namespace")
        finally:
            self.hf.namespace_delete(namespace=other, confirm=other)

    def test_untyped_call_and_server_errors(self) -> None:
        with self.assertRaises(HoldfastError) as caught:
            self.hf.call("memory_search", {"qurey": "typo"})
        self.assertEqual(caught.exception.code, "invalid_argument")
        self.assertIn("query", caught.exception.message)
        self.assertIn("valid_fields", caught.exception.details)
        with self.assertRaises(HoldfastError) as caught:
            self.hf.call("no_such_operation")
        self.assertEqual(caught.exception.code, "unknown_operation")


if __name__ == "__main__":
    unittest.main()
