import json, tempfile, types, unittest
from pathlib import Path
from unittest.mock import patch
import bench
from test_bench import FakeClient, script, logrows


def item(i, text, **kw):
    ref = {"kind": "belief", "id": f"b{i}", "revision": 1}
    return {"ref": ref, "kind": "belief", "text": text, "record_kind": "fact", "attribution": "user",
            "home_context_ids": ["ctx_0123456789abcdef"], **kw}


def recall_of(items):
    return {"status": "matches", "items": items, "coverage": {"truncated": False}}


class FakeRuntimeTools(bench.Tools):
    """Tools whose Minerva calls are canned: no process, no store."""
    def __init__(self, recall_items, evidence_items=None, **kw):
        super().__init__("none", "none", "owner", **kw)
        self.recall_items, self.evidence_items, self.requests = recall_items, evidence_items, []

    def _run(self, args, req=None, search_params=None):
        self.requests.append((args[:2], req))
        if args[:2] == ["memory", "recall"]:
            return recall_of(self.recall_items), 1
        if args[:2] == ["memory", "evidence"]:
            if self.evidence_items is None:
                return None, 1  # evidence failed
            return {"items": self.evidence_items, "truncated": False}, 1
        return None, 1


def quote(n, when):
    q = {"quote": f"q{n}", "actor": "user", "span": {"event_id": f"e{n}", "revision": 1, "part_index": 0, "utf8_start": 0, "utf8_end": 2}}
    return dict(q, occurred_at=when) if when else q


class NavigationTests(unittest.TestCase):
    def test_undated_item_does_not_break_the_call(self):
        t = FakeRuntimeTools([item(1, "dated", occurred_at="2026-05-01T00:00:00Z", occurred_at_precision="day"),
                              item(2, "undated"),
                              item(3, "from valid_from", valid_from="2026-04-01T00:00:00Z", valid_from_precision="month")])
        out, _ = t.call("recall", {"query": "x"})
        self.assertEqual(out.splitlines(), ["[h1 факт] (2026-05-01T00:00:00Z ~day) {fact, user, ctx_01234567} dated",
                                            "[h2 факт] (дата неизвестна) {fact, user, ctx_01234567} undated",
                                            "[h3 факт] (2026-04-01T00:00:00Z ~month) {fact, user, ctx_01234567} from valid_from"])
        self.assertEqual((t.trace[0]["status"], t.trace[0]["lines"], t.trace[0]["undated"]), ("ok", 3, 1))

    def test_occurred_at_wins_over_valid_from(self):
        self.assertEqual(bench.when({"occurred_at": "A", "valid_from": "B"}), "A")
        self.assertEqual(bench.when({"valid_from": "B"}), "B")
        self.assertEqual(bench.when({}), "")

    def test_evidence_and_open_without_time(self):
        r = {"items": [quote(1, None), {"actor": "user", "event": {"x": 1}}], "truncated": False}  # 2nd: event-level, skipped
        items, _, _ = bench.parse_evidence(r)
        self.assertEqual([(i["text"], i["time"]) for i in items], [("q1", "")])
        self.assertEqual(bench.parse_open({"ref": {}, "text": "t", "role": "user"})[0][0]["time"], "")

    def test_gist_date_range(self):
        gist = item(1, "retelling", record_kind="note", attribution="assistant")
        t = FakeRuntimeTools([gist], [quote(1, "2026-06-03T10:00:00Z"), quote(2, "2026-05-01T09:00:00Z"), quote(3, None)])
        out, _ = t.call("recall", {"query": "x"})
        self.assertEqual(out, "[h1 факт] (2026-05-01..2026-06-03 (по цитатам)) {note, assistant, ctx_01234567} retelling")
        self.assertEqual(t.trace[0]["undated"], 0)
        self.assertEqual(t.trace[0]["kinds"], ["note"])
        t = FakeRuntimeTools([gist], [quote(1, None)])  # no dated quotes -> unknown
        self.assertIn("(дата неизвестна)", t.call("recall", {"query": "x"})[0])
        t = FakeRuntimeTools([gist], None)  # evidence call failed -> silently unknown
        out, _ = t.call("recall", {"query": "x"})
        self.assertIn("(дата неизвестна)", out)
        self.assertEqual(t.trace[0]["status"], "ok")

    def test_facts_arm_drops_notes_and_keeps_eight(self):
        items = [item(i, f"f{i}", record_kind="note" if i % 3 == 0 else "fact", occurred_at="2026-05-01T00:00:00Z") for i in range(1, 17)]
        t = FakeRuntimeTools(items, arm="facts")
        out, _ = t.call("recall", {"query": "x"})
        self.assertEqual(t.requests[0][1]["max_items"], 16)
        lines = out.splitlines()
        self.assertEqual(len(lines), 8)
        self.assertNotIn("note", out)
        self.assertEqual(t.trace[0]["kinds"], ["fact"])
        t = FakeRuntimeTools(items, arm="all")
        self.assertEqual(t.call("recall", {"query": "x"})[0].count("\n") + 1, 16)
        self.assertEqual(t.requests[0][1]["max_items"], 8)

    def test_raw_arm_refuses_recall_and_evidence_at_dispatch(self):
        t = FakeRuntimeTools([item(1, "fact", occurred_at="2026-05-01T00:00:00Z")], arm="raw")
        for name, inp in (("recall", {"query": "x"}), ("evidence", {"handle": "h1"})):
            out, _ = t.call(name, inp)
            self.assertEqual(out, f"tool failed: {name} is not available")
        self.assertEqual(t.requests, [])  # never reached Minerva
        self.assertEqual([r["status"] for r in t.trace], ["error", "error"])
        FakeRuntimeTools([], arm="facts").call("recall", {"query": "x"})  # other arms still dispatch

    def test_arm_tool_sets_and_prompt(self):
        names = lambda arm: [t["name"] for t in bench.tools_for(arm)]
        self.assertEqual(names("raw"), ["open_span", "search"])
        self.assertEqual(names("facts"), names("all"))
        self.assertIn("recall", names("all"))
        self.assertNotIn("recall", bench.system_prompt("2026-11-15", "raw"))
        self.assertIn("recall", bench.system_prompt("2026-11-15", "all"))
        self.assertNotIn("FACTS about the owner", json.dumps(bench.TOOLS))

    def test_trace_status_values(self):
        t = FakeRuntimeTools([])
        t.call("recall", {"query": "x"})
        t.call("evidence", {"handle": "h9"})
        t.call("nosuch", {})
        t.recall_items = [{"nope": 1}]
        t.call("recall", {"query": "x"})
        self.assertEqual([r["status"] for r in t.trace], ["empty", "error", "error", "unexpected"])
        self.assertEqual(t.trace[0]["input"], {"query": "x"})

    def test_ask_writes_trace_and_arm_to_log(self):
        d = Path(tempfile.mkdtemp())
        cfg = types.SimpleNamespace(minerva="none", store="none", space="owner", max_tool_calls=10, label="A",
                                    log=str(d / "log.jsonl"), embedding_config=None, arm="all")
        money = bench.Money(d / "ledger.jsonl", 5, 30)
        items = [item(1, "dated", occurred_at="2026-05-01T00:00:00Z"), item(2, "undated")]
        with patch.object(bench.Tools, "_run", lambda self, args, req=None, search_params=None: (recall_of(items), 7)):
            answers = iter(["вопрос", "1", ""])
            bench.cmd_ask(FakeClient(script()), cfg, money, inp=lambda p: next(answers))
        rows = logrows(cfg.log, tool_calls=True)
        tc, ask = rows[0], rows[1]
        self.assertEqual((tc["kind"], tc["tool"], tc["status"], tc["lines"], tc["undated"], tc["ms"], tc["arm"], tc["label"]),
                         ("tool_call", "recall", "ok", 2, 1, 7, "all", "A"))
        self.assertEqual(tc["kinds"], ["fact"])
        self.assertEqual((ask["kind"], ask["arm"], ask["qid"]), ("ask", "all", tc["qid"]))

    def test_raw_arm_sends_only_search_and_open_span(self):
        d = Path(tempfile.mkdtemp())
        cfg = types.SimpleNamespace(minerva="none", store="none", space="owner", max_tool_calls=10, label="A",
                                    embedding_config=None, arm="raw")
        c = FakeClient(script())
        bench.ask_question(c, cfg, bench.Money(d / "l.jsonl", 5, 30), "q", quiet=True)
        self.assertEqual([t["name"] for t in c.calls[0]["tools"]], ["open_span", "search"])
        self.assertNotIn("recall", c.calls[0]["system"])


if __name__ == "__main__":
    unittest.main()
