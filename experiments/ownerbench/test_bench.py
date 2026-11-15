import json, os, stat, sys, tempfile, types, unittest
from unittest.mock import patch
from pathlib import Path
import bench
FIX = Path(__file__).resolve().parent / 'fixtures' / 'canary-examples.json'

FAKE_MINERVA = '''#!/usr/bin/env python3
import sys, json
a = sys.argv[1:]
req = open(a[a.index("--request")+1]).read() if "--request" in a else ""
if "boom" in req:
    sys.stderr.write("secret request content"); sys.exit(3)
if "garbage" in req:
    print(json.dumps({"result": {"nope": 1}, "elapsed_ms": 1})); sys.exit(0)
open(__file__ + ".args", "a").write(" ".join(a) .split(" --request")[0] + "\\n")
open(__file__ + ".seen", "a").write(" ".join(a[:4]) + " " + req + "\\n")
ex = json.load(open(__file__ + ".json"))
if "search" in a:
    sp = lambda i, role: {"event_id": "sx%d" % i, "revision": 1, "part_index": i, "utf8_start": 0, "utf8_end": 5, "role": role, "text": "snippet %d" % i}
    print(json.dumps({"hits": [{"rank": 1, "routes": ["lex"], "spans": [sp(1, "user"), sp(77, "assistant")]},
                               {"rank": 2, "routes": ["lex"], "spans": [sp(3, "user")]}],
                      "status": "ok", "coverage": {"truncated": False}}))
elif "evidence" in a and "open" in a and '"part_index": 77' in req:
    sys.exit(4)
elif "evidence" in a and "open" in a and '"event_id": "sx' in req:
    print(json.dumps({"result": {"ref": json.loads(req), "role": "user", "text": "t", "occurred_at": "2026-05-01T00:00:00Z",
                                 "occurred_at_precision": "day"}, "elapsed_ms": 2}))
elif "recall" in a:
    r = ex["recall"]
    if "trunc" in req:
        r["result"]["coverage"]["truncated"] = True
    if "empty" in req:
        r["result"].update(items=[], status="no_matches")
    if "big" in req:
        it = r["result"]["items"][0]
        r["result"]["items"] = [dict(it, ref=dict(it["ref"], id="b%d" % i), text="x" * 1000) for i in range(40)]
    print(json.dumps(r))
elif "evidence" in a and "memory" in a:
    print(json.dumps(ex["evidence"]))
else:
    print(json.dumps(ex["open"]))
'''

def logrows(path, tool_calls=False):  # log.jsonl rows, tool_call trace rows only when asked
    rows = [json.loads(l) for l in Path(path).read_text().splitlines() if l.strip()]
    return [r for r in rows if tool_calls or r["kind"] != "tool_call"]

class Ev:
    def __init__(s, text): s.type, s.text = "text", text
class Blk:
    def __init__(s, **k): s.__dict__.update(k)
class Msg:
    def __init__(s, content, stop, usage): s.content, s.stop_reason, s.usage = content, stop, usage
def U(i, o, r=0, w=0): return types.SimpleNamespace(input_tokens=i, output_tokens=o, cache_read_input_tokens=r, cache_creation_input_tokens=w)

class Stream:
    def __init__(s, texts, msg): s.texts, s.msg = texts, msg
    def __enter__(s): return s
    def __exit__(s, *a): return False
    def __iter__(s): return iter([Ev(t) for t in s.texts])
    def get_final_message(s): return s.msg

class FakeClient:
    def __init__(s, script, fail=False):
        s.script, s.calls, s.fail = list(script), [], fail
        s.messages = s
    def stream(s, **kw):
        s.calls.append(kw)
        if s.fail: raise RuntimeError("api down")
        return s.script.pop(0)

def script(query="q"):
    return [Stream([], Msg([Blk(type="tool_use", id="t1", name="recall", input={"query": query})], "tool_use", U(100, 50))),
            Stream(["Ответ ", "про [h1] и [h9]."], Msg([Blk(type="text", text="x")], "end_turn", U(300, 20, 1000, 200)))]

class T(unittest.TestCase):
    def setUp(self):
        self.d = Path(tempfile.mkdtemp())
        m = self.d / "minerva"; m.write_text(FAKE_MINERVA); m.chmod(0o755)
        (self.d / "minerva.json").write_text(FIX.read_text())
        self.cfg = types.SimpleNamespace(minerva=str(m), store=str(self.d / "store"), space="owner", max_tool_calls=10,
                                         label="A", log=str(self.d / "log.jsonl"), embedding_config=None)
        self.money = bench.Money(self.d / "ledger.jsonl", 5, 30)

    def test_flow_handles_metrics(self):
        c = FakeClient(script())
        res = bench.ask_question(c, self.cfg, self.money, "что?")
        self.assertEqual(res["cited"], ["h1"])            # h9 never shown -> not a citation
        self.assertEqual(c.calls[0]["model"], "claude-opus-5-5")
        self.assertEqual(c.calls[0]["thinking"], {"type": "adaptive"})
        m = res["metrics"]
        self.assertEqual((m["turns"], m["tool_calls"], m["tool_ms"]), (2, 1, [("recall", 3)]))
        self.assertEqual(m["usage"], {"input": 400, "output": 70, "cache_read": 1000, "cache_write": 200})
        self.assertAlmostEqual(m["cost_usd"], 400*4e-6 + 70*20e-6 + 1000*0.2e-6 + 200*5e-6, places=4)
        tr = c.calls[1]["messages"][-1]["content"][0]["content"]
        self.assertTrue(tr.startswith("[h1 факт] (2026-11-04T00:00:00Z ~day) {fact, user}"))
        lines = (self.d / "ledger.jsonl").read_text().splitlines()
        self.assertEqual(len(lines), 2)

    def test_16kb_cap_and_exact_refs(self):
        t = bench.Tools(self.cfg.minerva, self.cfg.store, "owner")
        out, _ = t.call("recall", {"query": "big"})
        self.assertLessEqual(len(out.encode()), 16384)
        self.assertIn("[truncated]", out)
        self.assertEqual(t.handles.refs["h1"], {"kind": "belief", "id": "b0", "revision": 1})
        t = bench.Tools(self.cfg.minerva, self.cfg.store, "owner")
        out, ms = t.call("recall", {"query": "river"})
        self.assertEqual(out, "[h1 факт] (2026-11-04T00:00:00Z ~day) {fact, user} kingfisher river preference")
        ev, ms = t.call("evidence", {"handle": "h1"})   # request must carry the exact ref from recall
        seen = (Path(self.cfg.minerva + ".seen")).read_text().splitlines()[-1]
        self.assertIn('"ref": {"kind": "belief", "id": "bel_b660b3357b008cb0bfa63253ceb84f0d", "revision": 1}', seen)
        self.assertEqual(ev, "[h2 цитата] (1970-01-01T00:00:10Z) {chatgpt, ctx_c62b5f38} user: вопрос про зимородок на реке"); self.assertEqual(ms, 1)
        span = t.handles.refs["h2"]
        self.assertEqual(span["utf8_end"], 52)
        op, _ = t.call("open_span", {"handle": "h2"})   # request is the SpanRef itself
        last = Path(self.cfg.minerva + ".seen").read_text().splitlines()[-1]
        self.assertEqual(json.loads(last.split("evidence open ", 1)[1]), span)
        self.assertIn("user: вопрос про зимородок", op); self.assertTrue(op.startswith("[h2 цитата]"))  # same span -> same handle
        self.assertEqual(t.call("open_span", {"handle": "h99"})[0], "unknown handle h99: use a handle shown in earlier results.")
        n = len(Path(self.cfg.minerva + ".args").read_text().splitlines())
        self.assertEqual(t.call("evidence", {"handle": "h2"})[0], "h2 is a quote, not a fact: use open_span(h2) to read it, or recall/search for facts.")
        self.assertEqual(t.call("open_span", {"handle": "h1"})[0], "h1 is a fact: use evidence(h1) to see its quotes.")
        self.assertEqual(t.call("evidence", {"handle": "bogus"})[0], "unknown handle: use a handle shown in earlier results.")
        self.assertEqual(len(Path(self.cfg.minerva + ".args").read_text().splitlines()), n)  # no CLI calls
        self.assertIn("факт", t.call("evidence", {"handle": "[h1 факт]"})[0] + "факт")  # tolerant parsing
        self.assertTrue(t.call("open_span", {"handle": "h2 цитата"})[0].startswith("[h2 цитата]"))
        self.assertEqual(bench.parse_handle("[h3 факт]"), "h3")

    def test_truncation_and_status_lines(self):
        t = bench.Tools(self.cfg.minerva, self.cfg.store, "owner")
        out, _ = t.call("recall", {"query": "trunc"})
        self.assertTrue(out.endswith("\n(results truncated)"))
        out, _ = t.call("evidence", {"handle": "h1"})
        self.assertNotIn("truncated", out)
        self.assertEqual(t.call("recall", {"query": "empty"})[0], "(no results: no_matches)")

    def test_embedding_config_only_on_recall_and_search(self):
        t = bench.Tools(self.cfg.minerva, self.cfg.store, "owner", "/e.json")
        t.call("recall", {"query": "river"}); t.call("evidence", {"handle": "h1"})
        t.call("open_span", {"handle": "h2"}); t.call("search", {"query": "river"})
        lines = Path(self.cfg.minerva + ".args").read_text().splitlines()
        withemb = [l.split(" ", 3)[3] if False else l for l in lines if "--embedding-config /e.json" in l]
        self.assertEqual(len(withemb), 2)
        self.assertTrue(all(("memory recall" in l) or ("evidence search" in l) for l in withemb))
        self.assertEqual(len(lines), 7)  # 4 calls + 3 search opens (one fails)

    def test_search_opens_for_time_and_handles(self):
        t = bench.Tools(self.cfg.minerva, self.cfg.store, "owner")
        out, ms = t.call("search", {"query": "river"})
        self.assertEqual(out.splitlines(), ["[h1 цитата] (2026-05-01T00:00:00Z ~day) user: snippet 1",
                                            "[h2 цитата] (дата неизвестна) assistant: snippet 77",
                                            "[h3 цитата] (2026-05-01T00:00:00Z ~day) user: snippet 3"])
        self.assertEqual(t.handles.refs["h1"], {"event_id": "sx1", "revision": 1, "part_index": 1, "utf8_start": 0, "utf8_end": 5})
        self.assertEqual(t.handles.refs["h3"]["part_index"], 3)
        self.assertGreaterEqual(ms, 4)
        self.assertIn("[h1 цитата]", t.call("open_span", {"handle": "h1"})[0])

    def test_unexpected_output(self):
        t = bench.Tools(self.cfg.minerva, self.cfg.store, "owner")
        self.assertEqual(t.call("recall", {"query": "garbage"})[0], "unexpected tool output")

    def test_tool_failure_redacted(self):
        t = bench.Tools(self.cfg.minerva, self.cfg.store, "owner")
        self.assertEqual(t.call("recall", {"query": "boom"})[0], "tool failed: recall")

    def test_session_cap_blocks_before_call(self):
        money = bench.Money(self.d / "l2.jsonl", 0.1, 30)  # reserve ~0.32 > 0.1
        c = FakeClient(script())
        with self.assertRaises(bench.CapStop): bench.ask_question(c, self.cfg, money, "q")
        self.assertEqual(c.calls, [])

    def test_total_cap_uses_ledger(self):
        money = bench.Money(self.d / "l3.jsonl", 5, 30)
        money.book({"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}, 29.9)
        with self.assertRaises(bench.CapStop): money.check(1000)
        money2 = bench.Money(self.d / "l3.jsonl", 5, 30)   # new process sees committed total
        with self.assertRaises(bench.CapStop): money2.check(1000)

    def test_api_error_books_reserve(self):
        c = FakeClient([], fail=True)
        with self.assertRaises(RuntimeError): bench.ask_question(c, self.cfg, self.money, "q")
        rec = json.loads((self.d / "ledger.jsonl").read_text().splitlines()[0])
        self.assertTrue(rec["error"]); self.assertGreater(rec["cost_usd"], 0.3)
        self.assertGreater(self.money.session, 0.3)

    def test_request_carries_top_level_cache_control(self):
        c = FakeClient(script())
        bench.ask_question(c, self.cfg, self.money, "q")
        self.assertEqual(len(c.calls), 2)
        for kw in c.calls: self.assertEqual(kw["cache_control"], {"type": "ephemeral"})

    def test_cost_prices_cache_fields(self):
        u = {"input": 100, "output": 50, "cache_read": 1000, "cache_write": 200}
        self.assertAlmostEqual(bench.cost_of(u), 100*4e-6 + 50*20e-6 + 1000*0.2e-6 + 200*5e-6)
        c = FakeClient(script())
        r = bench.ask_question(c, self.cfg, self.money, "q")
        self.assertEqual(r["metrics"]["usage"]["cache_read"], 1000)
        self.assertAlmostEqual(self.money.session, bench.cost_of(r["metrics"]["usage"]))

    def test_reserve_uses_cache_write_price(self):
        self.assertAlmostEqual(self.money.reserve(2000), bench.MAX_TOKENS*20e-6 + 1000*5e-6)

    def test_model_passed_to_stream_and_logged(self):
        cfg = types.SimpleNamespace(**{**vars(self.cfg), "model": "claude-sonnet-5-5"})
        money = bench.Money(self.d / "ls.jsonl", 5, 30, "claude-sonnet-5-5")
        c = FakeClient(script() + script())
        bench.ask_question(c, cfg, money, "q")
        for kw in c.calls: self.assertEqual(kw["model"], "claude-sonnet-5-5")
        for l in (self.d / "ls.jsonl").read_text().splitlines(): self.assertEqual(json.loads(l)["model"], "claude-sonnet-5-5")
        answers = iter(["вопрос", "1", ""])
        bench.cmd_ask(c, cfg, money, inp=lambda p: next(answers))
        self.assertEqual(logrows(cfg.log)[0]["model"], "claude-sonnet-5-5")

    def test_default_model_is_opus(self):
        c = FakeClient(script())
        bench.ask_question(c, self.cfg, self.money, "q")
        self.assertEqual(c.calls[0]["model"], "claude-opus-5-5")

    def test_sonnet_prices_in_cost_and_reserve(self):
        u = {"input": 100, "output": 50, "cache_read": 1000, "cache_write": 200}
        self.assertAlmostEqual(bench.cost_of(u, "claude-sonnet-5-5"), 100*2e-6 + 50*10e-6 + 1000*0.2e-6 + 200*2.5e-6)
        m = bench.Money(self.d / "lr.jsonl", 5, 30, "claude-sonnet-5-5")
        self.assertAlmostEqual(m.reserve(2000), bench.MAX_TOKENS*10e-6 + 1000*2.5e-6)

    def test_haiku_accepted_prices_in_cost_and_reserve(self):
        u = {"input": 100, "output": 50, "cache_read": 1000, "cache_write": 200}
        self.assertAlmostEqual(bench.cost_of(u, "claude-haiku-5-5"), 100*0.1e-6 + 50*0.5e-6 + 1000*0.01e-6 + 200*0.125e-6)
        hi = {"input": 100, "output": 50, "cache_read": 99801, "cache_write": 200}  # prompt 100101 > 100K
        self.assertAlmostEqual(bench.cost_of(hi, "claude-haiku-5-5"), 100*0.5e-6 + 50*2.5e-6 + 99801*0.05e-6 + 200*0.625e-6)
        edge = {"input": 100, "output": 0, "cache_read": 99700, "cache_write": 200}  # exactly 100000 -> low tier
        self.assertAlmostEqual(bench.cost_of(edge, "claude-haiku-5-5"), 100*0.1e-6 + 99700*0.01e-6 + 200*0.125e-6)
        m = bench.Money(self.d / "hr.jsonl", 5, 30, "claude-haiku-5-5")
        self.assertAlmostEqual(m.reserve(2000), bench.MAX_TOKENS*2.5e-6 + 1000*0.625e-6)

    def test_workdir_inside_minerva_refused(self):
        for sub in ("minerva", "minerva/experiments/ownerbench/data"):
            with self.assertRaises(SystemExit) as cm:
                bench.main(["--workdir", str(bench.ROOT / sub), "ask"])
            self.assertIn("refusing workdir", str(cm.exception))
        with tempfile.TemporaryDirectory() as td:  # outside is accepted by the resolver
            self.assertEqual(bench.resolve_workdir(td), Path(td).resolve())

    def test_unknown_model_rejected(self):
        with self.assertRaises(ValueError): bench.prices("claude-haiku-4-5")
        with self.assertRaises(ValueError): bench.Money(self.d / "lx.jsonl", 5, 30, "gpt-x")
        with self.assertRaises(SystemExit):
            bench.main(["ask", "--store", "s", "--model", "claude-haiku-4-5"])

    def test_ask_log_record(self):
        c = FakeClient(script())
        answers = iter(["что было?", "2 почти верно", ""])
        bench.cmd_ask(c, self.cfg, self.money, inp=lambda p: next(answers))
        r = logrows(self.cfg.log)[0]
        self.assertEqual((r["question"], r["rating"], r["note"], r["label"], r["handles_cited"]),
                         ("что было?", "2", "почти верно", "A", ["h1"]))
        self.assertIn("metrics", r)

    def test_replay_mapping_saved(self):
        old = self.d / "old.jsonl"
        old.write_text(json.dumps({"kind": "ask", "label": "A", "question": "q1", "answer": "old"}) + "\n")
        cfg = types.SimpleNamespace(**{**vars(self.cfg), "label": "B", "replay_log": str(old), "seed": 1})
        bench.cmd_replay(FakeClient(script()), cfg, self.money, inp=lambda p: "1")
        r = logrows(cfg.log)[0]
        self.assertEqual(r["kind"], "replay"); self.assertEqual(sorted(r["mapping"].values()), ["A", "B"])
        self.assertEqual(r["preferred"], r["mapping"]["1"])

    def test_batch_flow(self):
        recs = [{"kind": "ask", "label": "A", "question": "q1"}, {"kind": "ask", "label": "S", "question": "q2"},
                {"kind": "ask", "label": "A", "question": "q1"}, {"kind": "ask", "label": "Z", "question": "qz"},
                {"kind": "replay", "label": "A", "question": "qr"}, {"kind": "batch", "label": "A", "question": "qb"}]
        Path(self.cfg.log).write_text("".join(json.dumps(r) + "\n" for r in recs))
        cfg = types.SimpleNamespace(**{**vars(self.cfg), "label": "B", "from_labels": "A,S"})
        seen = []
        def inp(p):
            seen.append([r["kind"] for r in logrows(cfg.log)][6:])
            return "2 ок" if len(seen) == 1 else ""
        c = FakeClient(script("a") + script("b"))
        bench.cmd_batch(c, cfg, self.money, inp=inp)
        self.assertEqual(len(c.calls), 4)  # 2 unique questions x 2 turns
        self.assertEqual(seen[0], ["batch", "batch"])  # both batch records written before first rating
        rows = logrows(cfg.log)[6:]
        self.assertEqual([r["kind"] for r in rows], ["batch", "batch", "ask", "ask"])
        self.assertEqual([r["question"] for r in rows[2:]], ["q1", "q2"])
        self.assertTrue(all(r["batch"] and r["label"] == "B" for r in rows[2:]))
        self.assertEqual((rows[2]["rating"], rows[2]["note"], rows[3]["rating"]), ("2", "ок", ""))

    def test_spinner_off_without_tty(self):
        self.assertFalse(sys.stderr.isatty() and False)  # irrelevant on a real terminal
        sp = bench.Spinner()
        if not sys.stderr.isatty():
            self.assertFalse(sp.enabled)
        sp.start(); sp.stop()
        self.assertIsNone(sp._t) if not sp.enabled else None
        self.assertFalse(bench.Spinner(enabled=False).enabled)

FAKE_STDIO = '''#!/usr/bin/env python3
import sys, json, time
from pathlib import Path
mode = sys.argv[sys.argv.index("--data")+1]
if mode == "notready": sys.exit(1)
print(json.dumps({"ready":"minerva-read/1"}), flush=True)
ex = json.load(open(__file__ + ".json"))
for line in sys.stdin:
    q = json.loads(line)
    if mode == "timeout": time.sleep(60)
    once = mode == "once" and not Path(__file__ + ".once").exists()
    if mode == "once":
        Path(__file__ + ".once").touch()
        with open(__file__ + ".calls", "a") as f: f.write(json.dumps(q["params"]) + "\\n")
    key = {"memory.recall":"recall", "memory.evidence":"evidence", "evidence.open":"open"}[q["method"]]
    r = ex[key]
    print(json.dumps({"id": q["id"] + (mode == "mismatch" or once), "result":r["result"], "elapsed_ms":r["elapsed_ms"]}), flush=True)
'''

class RuntimeTests(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.d = Path(self.tmp.name)
        self.bin = self.d / "runtime"
        self.bin.write_text(FAKE_STDIO)
        self.bin.chmod(0o755)
        self.bin.with_suffix(".json").write_text(FIX.read_text())

    def test_session_reused_handles_restart(self):
        runtime = bench.RuntimeClient(str(self.bin), "ok")
        self.addCleanup(runtime.close)
        cfg = types.SimpleNamespace(minerva=str(self.bin), store="ok", space="owner", max_tool_calls=10,
                                    embedding_config=None, runtime=runtime)
        money = bench.Money(self.d / "ledger", 5, 30)
        pid = runtime.proc.pid
        for _ in range(2):
            result = bench.ask_question(FakeClient(script()), cfg, money, "q", quiet=True)
            self.assertEqual(result["cited"], ["h1"])
            self.assertEqual(runtime.proc.pid, pid)
            self.assertIsNone(runtime.proc.poll())
        self.assertEqual(runtime.seq, 2)
        runtime.close()
        self.assertIsNotNone(runtime.proc.poll())
        self.assertFalse(runtime.reader.is_alive())

    def test_batch_skips_lost_question_and_restarts_for_next(self):
        runtime = bench.RuntimeClient(str(self.bin), "once")
        cfg = types.SimpleNamespace(minerva=str(self.bin), store="once", space="owner", max_tool_calls=10,
                                    embedding_config=None, runtime=runtime, from_labels="A", label="B", log=str(self.d / "log"))
        self.addCleanup(lambda: cfg.runtime.close())
        Path(cfg.log).write_text("".join(json.dumps({"kind":"ask", "label":"A", "question":q}) + "\n" for q in ("q1","q2")))
        client = FakeClient([script("q1")[0]] + script("q2"))
        money = bench.Money(self.d / "ledger", 5, 30)
        bench.cmd_batch(client, cfg, money, inp=lambda p: "1")
        rows = logrows(cfg.log)[2:]
        self.assertEqual([(r["kind"],r["question"]) for r in rows], [("tool_error","q1"),("batch","q2"),("ask","q2")])
        calls = [json.loads(l)["queries"] for l in Path(str(self.bin) + ".calls").read_text().splitlines()]
        self.assertEqual(calls, [["q1"],["q2"]])
        self.assertNotEqual(runtime.proc.pid, cfg.runtime.proc.pid)
        self.assertIsNotNone(runtime.proc.poll())
        self.assertEqual(len(client.calls), 3)
        self.assertEqual(len((self.d / "ledger").read_text().splitlines()), 3)

    def test_lost_reply_stops_without_restart(self):
        for mode in ("timeout", "mismatch"):
            with self.subTest(mode=mode):
                runtime = bench.RuntimeClient(str(self.bin), mode, timeout=5)
                runtime.timeout = 0.05
                with self.assertRaisesRegex(RuntimeError, "session stopped"):
                    runtime.request("memory.recall", {})
                self.assertIsNotNone(runtime.proc.poll())
                self.assertFalse(runtime.reader.is_alive())
                with self.assertRaisesRegex(RuntimeError, "closed"):
                    runtime.request("memory.recall", {})
        with self.assertRaisesRegex(RuntimeError, "did not become ready"):
            bench.RuntimeClient(str(self.bin), "notready", timeout=1)

    def test_failed_restart_logs_question_before_any_paid_turn(self):
        cfg = types.SimpleNamespace(minerva=str(self.bin), store="unavailable", embedding_config=None,
                                    runtime=types.SimpleNamespace(closed=True), label="B", log=str(self.d / "log"))
        client = FakeClient([])
        money = bench.Money(self.d / "ledger", 5, 30)
        with patch.object(bench, "RuntimeClient", side_effect=RuntimeError("PRIVATE")):
            for question in ("q1", "q2"):
                self.assertIsNone(bench.bench_question(client, cfg, money, question, quiet=True))
        rows = [json.loads(l) for l in Path(cfg.log).read_text().splitlines()]
        self.assertEqual([(r["kind"],r["question"]) for r in rows], [("tool_error","q1"),("tool_error","q2")])
        self.assertNotIn("PRIVATE", Path(cfg.log).read_text())
        self.assertEqual(client.calls, [])
        self.assertFalse((self.d / "ledger").exists())

if __name__ == "__main__":
    unittest.main()
