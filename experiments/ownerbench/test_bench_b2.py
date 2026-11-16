import json, unittest
import bench
from test_bench_navigation import FakeRuntimeTools, item

SPAN = {"event_id": "e1", "revision": 2, "part_index": 0, "utf8_start": 10, "utf8_end": 20}
PAGE = {"truncated": False, "items": [
    {"ref": {"event_id": "e0", "revision": 1}, "conversation_id": "conv_0123456789ab", "role": "user", "source_time": {"at": "2026-05-01", "precision": "day", "source": "x"},
     "parts": [{"ref": {"event_id": "e0", "revision": 1, "part_index": 0, "utf8_start": 0, "utf8_end": 4}, "text": "prev", "total_bytes": 4}], "total_parts": 1},
    {"ref": {"event_id": "e1", "revision": 2}, "conversation_id": "conv_0123456789ab", "role": "assistant", "occurred_at": "2026-05-01T10:00:00Z",
     "parts": [{"ref": SPAN, "text": "window text", "total_bytes": 500}], "total_parts": 1, "truncated": True}]}
HITS = {"hits": [{"spans": [{"event_id": "e5", "revision": 1, "part_index": 0, "utf8_start": 0, "utf8_end": 8, "role": "user", "text": "red boat"}]}],
        "status": "ok", "coverage": {"truncated": False}}
OPENED = {"ref": {}, "role": "user", "text": "t", "occurred_at": "2026-04-01T00:00:00Z"}


class Fake(FakeRuntimeTools):
    def _run(self, args, req=None, search_params=None):
        if args[:1] == ["source"]:
            self.requests.append((args[:2], req))
            return {"search": HITS, "around": PAGE, "timeline": PAGE}[args[1]], 1
        if args[:2] == ["evidence", "search"]:
            self.requests.append((args[:2], search_params))
            return HITS, 1
        if args[:2] == ["evidence", "open"]:
            return OPENED, 1
        return super()._run(args, req, search_params)


def tools(arm="all"):
    t = Fake([item(1, "a fact", occurred_at="2026-05-01T00:00:00Z")], arm=arm, runtime=object())
    t.call("recall", {"query": "x"})          # h1 = fact
    t.handles.add({"ref": SPAN, "kind": "quote", "text": "q", "time": ""})  # h2 = quote with a SpanRef
    return t


class B2Tests(unittest.TestCase):
    def test_around_quote_sends_span_and_renders_anchor_first(self):
        t = tools()
        out, _ = t.call("around", {"handle": "h2", "after": 1})
        self.assertEqual(t.requests[-1], (["source", "around"], {"span": SPAN, "before": 3, "after": 1, "max_bytes": 12000}))
        lines = out.splitlines()
        self.assertIn("{anchor, conv_0123456", lines[0])
        self.assertIn("[bytes 10-20 of 500] window text", lines[0])
        self.assertIn("{before, conv_0123456", lines[1])
        self.assertEqual(t.handles.refs["h2"], SPAN)  # same span, same handle
        self.assertEqual(t.call("around", {"handle": "h3"})[0].splitlines()[0][:4], "[h3 ")  # neighbour handle reusable
        self.assertEqual(t.trace[0]["tool"], "recall")

    def test_around_refuses_fact(self):
        t = tools()
        n = len(t.requests)
        self.assertEqual(t.call("around", {"handle": "h1"})[0], "h1 is a fact: around does not apply; use evidence(h1) or search with within=h1.")
        self.assertEqual(len(t.requests), n)

    def test_scoped_search_is_dense_evidence_search_with_scope(self):
        t = tools()
        out, _ = t.call("search", {"query": "boat", "within": "h2", "workspace": "/w/p"})
        self.assertEqual(t.requests[-1], (["evidence", "search"], {"space_id": "owner", "query": "boat", "max_items": 8, "quotes": True,
                         "scope": {"source": {"event_id": "e1", "revision": 2}, "workspace_prefix": "/w/p"}}))
        self.assertEqual(out, "[h3 цитата] (2026-04-01T00:00:00Z) user: red boat")
        self.assertEqual(t.handles.refs["h3"]["part_index"], 0)  # SpanRef quote: around gets span
        t.call("search", {"query": "boat", "within": "h1"})
        self.assertEqual(t.requests[-1][1]["scope"], {"memory": {"kind": "belief", "id": "b1", "revision": 1}})
        self.assertEqual([r["scoped"] for r in t.trace if r["tool"] == "search"], [True, True])
        self.assertEqual(t.call("search", {"query": "b", "within": "h99"})[0], "unknown handle h99: use a handle shown in earlier results.")
        self.assertTrue(t.call("search", {"query": "b", "workspace": "/w"})[0].startswith("tool failed: search needs `within`"))
        t.runtime = None  # cli transport has no scope flag
        self.assertEqual(t.call("search", {"query": "b", "within": "h2"})[0], "tool failed: scoped search needs the stdio transport")

    def test_timeline(self):
        t = tools()
        t.call("timeline", {"within": "h2", "until": "2026-05-02T00:00:00Z", "limit": 500})
        self.assertEqual(t.requests[-1], (["source", "timeline"], {"space_id": "owner", "scope": {"source": {"event_id": "e1", "revision": 2}},
                                                                    "until": "2026-05-02T00:00:00Z", "limit": 50, "max_bytes": 12000}))
        self.assertEqual(t.call("timeline", {"workspace": "/w", "since": "2026-05-01"})[0], "tool failed: timeline needs `within` (a handle)")
        self.assertTrue(t.call("timeline", {"within": "h2", "since": "May"})[0].startswith("tool failed"))

    def test_top_refuses_unscoped_search_but_raw_and_all_allow(self):
        t = tools("top")
        n = len(t.requests)
        out, _ = t.call("search", {"query": "boat"})
        self.assertTrue(out.startswith("tool failed: search needs `within`"))
        self.assertEqual((len(t.requests), t.trace[-1]["status"], t.trace[-1]["scoped"]), (n, "error", False))
        self.assertIn("red boat", t.call("search", {"query": "boat", "within": "h2"})[0])
        self.assertNotIn("EXACT", json.dumps(bench.TOOLS) + bench.system_prompt("d", "top"))
        self.assertIn("recall", bench.system_prompt("2026-11-15", "top"))
        self.assertIn("top-down", bench.system_prompt("2026-11-15", "top"))
        names = lambda a: [x["name"] for x in bench.tools_for(a)]
        self.assertEqual(names("top"), ["recall", "evidence", "search", "around", "timeline"])
        self.assertEqual(names("raw"), ["search", "around", "timeline"])
        self.assertNotIn("recall", bench.system_prompt("2026-11-15", "raw"))
        self.assertEqual(Fake([], arm="raw").call("recall", {"query": "x"})[0], "tool failed: recall is not available")

    def test_unscoped_search_params_unchanged(self):
        sent = []
        class T(bench.Tools):
            def _run(self, args, req=None, search_params=None):
                sent.append((args, req, search_params))
                return None, 1
        T("m", "s", "owner", "/e.json").call("search", {"query": "boat"})
        self.assertEqual(sent, [(["evidence", "search", "--space", "owner", "--query", "boat", "--max-items", "8", "--quotes", "--embedding-config", "/e.json"],
                                 None, {"space_id": "owner", "query": "boat", "max_items": 8, "quotes": True})])

    def test_transports_method_and_params(self):
        class RT:  # stdio: method is "<args[0]>.<args[1]>"
            def __init__(s): s.sent = []
            def request(s, method, params): s.sent.append((method, params)); return (HITS if method == "evidence.search" else OPENED), 1
        rt = RT()
        t = bench.Tools("m", "s", "owner", runtime=rt)
        t.handles.add({"ref": SPAN, "kind": "quote", "text": "q", "time": ""})
        t.call("search", {"query": "boat", "within": "h1"})
        self.assertEqual(rt.sent[0], ("evidence.search", {"space_id": "owner", "query": "boat", "max_items": 8, "quotes": True,
                                                          "scope": {"source": {"event_id": "e1", "revision": 2}}}))
        import subprocess
        from unittest.mock import patch
        calls = []
        def run(cmd, **kw):
            calls.append(cmd)
            return subprocess.CompletedProcess(cmd, 0, json.dumps({"result": PAGE, "elapsed_ms": 1}).encode())
        with patch.object(subprocess, "run", run):
            t = bench.Tools("m", "s", "owner")
            t.handles.add({"ref": SPAN, "kind": "quote", "text": "q", "time": ""})
            t.call("around", {"handle": "h1"})
        self.assertEqual(calls[0][:5], ["m", "--data", "s", "source", "around"])
        self.assertEqual(calls[0][5], "--request")


class SourceTimeText(unittest.TestCase):
    def test_when_and_src_time_use_source_time(self):
        day = {"source_time": {"at": "2026-05-01", "precision": "day", "source": "x"}}
        bound = {"source_time": {"at": "2026-05-02T08:30:00Z", "precision": "not_after", "source": "file_mtime"}}
        for f in (bench.when, bench.src_time):
            self.assertEqual(f(day), "2026-05-01 ~day")
            self.assertEqual(f(bound), "not after 2026-05-02")
            self.assertEqual(f({}), "")
        self.assertEqual(bench.when({"occurred_at": "2026-05-03T10:00:00Z", **bound}), "2026-05-03T10:00:00Z")


if __name__ == "__main__":
    unittest.main()
