"""Synthetic tests for `variant` and the gpt-6-luna transport: no network, no keys."""
import io, json, sys, tempfile, unittest, urllib.request
from pathlib import Path
from unittest.mock import patch

import shortsleep as ss
import task_probe as tp
import test_shortsleep as base
import test_tasks as tt

SEG = ["s001"]


class Variant(base.Base):
    def setUp(self):
        super().setUp()
        tt.add_tasks(self.db)
        # source plan: day 2026-12-07 of the tasks conversation, split in two segments by area; s001 has one turn (m1, m2)
        self.src, _ = ss.prepare(self.cfg(probe="tasks", conversations=[tt.TC]), self.bench, today=ss.date(2026, 12, 12))
        self.plan = json.loads((self.src / "plan.json").read_text())
        self.out = str(Path(self.tmp.name) / "var")

    def cfg(self, **kw):
        return super().cfg(**{"probe": "tasks", "conversations": [tt.TC], **kw})

    def var(self, windows="s001", owner_only=False, **kw):
        return ss.variant(self.cfg(output_dir=self.out, **kw), self.bench, self.src, windows, owner_only)

    def new_plan(self, out):
        return json.loads((out / "plan.json").read_text())

    def test_whole_segment_prompt_is_identical(self):
        out, est = self.var("s001,s002")
        new = self.new_plan(out)
        self.assertEqual([s["prompt"] for s in new["segments"]], [s["prompt"] for s in self.plan["segments"]])
        self.assertEqual([s["messages"] for s in new["segments"]], [s["messages"] for s in self.plan["segments"]])
        self.assertEqual(new["variant"]["source_digest"], self.plan["digest"])
        self.assertEqual((new["schema_sha256"], new["probe"]), (self.plan["schema_sha256"], "tasks"))

    def test_window_keeps_fixed_memory_and_numbers(self):
        # one source segment of three whole turns: build it by hand from the s001 turn so numbering has gaps to cut
        a = self.plan["segments"][0]
        m = lambda n, turn, author: dict(a["messages"][0], n=n, turn_id=turn, author=author, text=f"msg{n}", time=a["messages"][0]["time"])
        msgs = [m(1, "t1", "owner"), m(2, "t1", "aluna"), m(3, "t2", "owner"), m(4, "t2", "aluna"), m(5, "t3", "owner"), m(6, "t3", "aluna")]
        long = dict(a, messages=msgs, turns=["t1", "t2", "t3"], prompt=a["prompt"][:len(a["prompt"]) - len(ss.render(a["messages"], ss.ZoneInfo("Europe/London")))]
                    + ss.render(msgs, ss.ZoneInfo("Europe/London")))
        plan = dict(self.plan, segments=[long])
        plan["digest"] = ss.plan_digest(plan)
        src = Path(self.tmp.name) / "src"
        src.mkdir()
        (src / "plan.json").write_text(json.dumps(plan))
        head = long["prompt"].split("<<m1 |")[0]
        out, est = ss.variant(self.cfg(output_dir=self.out), self.bench, src, "s001:3-4,s001:5-6")
        segs = self.new_plan(out)["segments"]
        self.assertEqual([(s["id"], s["source_segment"], s["window"]) for s in segs], [("v001", "s001", [3, 4]), ("v002", "s001", [5, 6])])
        self.assertTrue(segs[0]["prompt"].startswith(head))  # task block byte for byte
        self.assertIn("<<m3 |", segs[0]["prompt"])
        self.assertNotIn("<<m1 |", segs[0]["prompt"])
        self.assertNotIn("<<m5 |", segs[0]["prompt"])
        self.assertEqual((segs[0]["turns"], [x["n"] for x in segs[1]["messages"]]), (["t2"], [5, 6]))
        self.assertEqual(segs[0]["tasks"], long["tasks"])  # same T numbers and ids
        # a window is not the middle of a turn, and windows do not touch or repeat
        for bad in ("s001:2-4", "s001:3-3", "s001:4-3", "s001:3-4,s001:3-6", "s001:1-2,s001", "s001,s001", "s009", "", "s001:x-y", "s001:0-2"):
            with self.subTest(bad=bad), self.assertRaises(SystemExit):
                ss.variant(self.cfg(output_dir=self.out), self.bench, src, bad)
        o, _ = ss.variant(self.cfg(output_dir=self.out), self.bench, src, "s001:1-6", owner_only=True)
        s = self.new_plan(o)["segments"][0]
        self.assertEqual([x["n"] for x in s["messages"]], [1, 3, 5])  # owner numbering kept
        self.assertTrue(self.new_plan(o)["variant"]["owner_only"])

    def test_source_must_match_and_model_rule_are_new(self):
        rule = Path(self.tmp.name) / "rule.txt"
        rule.write_text("Новое правило.", encoding="utf-8")
        out, est = self.var("s001", model="claude-sonnet-5-5", task_rule_file=str(rule))
        new = self.new_plan(out)
        self.assertEqual((new["model"], new["rule_sha256"] == ss.hashlib.sha256("Новое правило.".encode()).hexdigest()), ("claude-sonnet-5-5", True))
        self.assertEqual(new["segments"][0]["in_tokens_reserve"], len(("Новое правило." + tp.SCHEMA_TEXT + new["segments"][0]["prompt"]).encode()) + ss.WRAP_TOKENS)
        for kw in ({"days": ["2026-12-08"]}, {"segment_chars": 1000}, {"timezone": "UTC"}, {"probe": "cards", "conversations": [base.CONV]}):
            with self.subTest(kw=kw), self.assertRaises(SystemExit):
                self.var("s001", **kw)
        p = self.new_plan(out)
        p["segments"][0]["prompt"] += "x"  # a changed plan no longer matches its digest
        (out / "plan.json").write_text(json.dumps(p))
        with self.assertRaises(SystemExit):
            ss.variant(self.cfg(output_dir=self.out), self.bench, out, "v001")

    def test_run_checks_rule_and_model_and_works_without_key_switch(self):
        rule = Path(self.tmp.name) / "rule.txt"
        rule.write_text("Правило B.", encoding="utf-8")
        out, est = self.var("s001", task_rule_file=str(rule))  # short_sleep is false here: variant still works
        fake = tt.Fake([json.dumps({"proposals": []})])
        run_cfg = self.cfg(short_sleep=True, max_usd=1.0, output_dir=self.out, task_rule_file=str(rule))
        res, rep = ss.run(run_cfg, out, 1.0, self.bench, transport=fake)
        self.assertEqual((fake.calls[0][1], rep["variant"]["windows"], rep["model"]), ("Правило B.", [{"id": "v001", "source": "s001", "window": [1, 2]}], "claude-haiku-5-5"))
        for kw in ({"task_rule_file": ""}, {"model": "claude-sonnet-5-5"}):
            with self.subTest(kw=kw), self.assertRaises(SystemExit):
                ss.run(dict(run_cfg, **kw), out, 1.0, self.bench, transport=tt.Fake([]))
        # the old plan is untouched
        self.assertEqual(json.loads((self.src / "plan.json").read_text()), self.plan)

    def test_luna_models_and_size(self):
        out, est = self.var("s001", model="gpt-6-luna")
        self.assertEqual(self.new_plan(out)["model"], "gpt-6-luna")
        with patch.object(ss, "LUNA_MAX_INPUT", 10), self.assertRaises(SystemExit):
            self.var("s001", model="gpt-6-luna")
        with patch.object(ss, "LUNA_MAX_INPUT", 10), self.assertRaises(SystemExit):
            ss.run(self.cfg(short_sleep=True, max_usd=1.0, model="gpt-6-luna"), out, 1.0, self.bench, transport=tt.Fake([]))
        with self.assertRaises(SystemExit):  # cards stays Haiku only
            ss.load_config(self._toml('probe="cards"\nmodel="gpt-6-luna"\n'))
        self.assertEqual(ss.load_config(self._toml('probe="tasks"\nmodel="gpt-6-luna"\n'))["model"], "gpt-6-luna")

    def _toml(self, extra):
        p = Path(self.tmp.name) / "c.toml"
        p.write_text(f'minerva_db="{self.db}"\noutput_dir="{self.out}"\nconversations=["a"]\ndays=["2026-12-07"]\n{extra}')
        return p


class Resp:
    def __init__(self, obj):
        self.data = json.dumps(obj).encode()

    def read(self):
        return self.data

    def __enter__(self):
        return self

    def __exit__(self, *a):
        return False


class OpenAI(unittest.TestCase):
    def call(self, response):
        seen = []

        def urlopen(req, timeout=None):
            seen.append((req, timeout))
            return Resp(response)

        with patch.dict("os.environ", {"OPENAI_API_KEY": "k-test"}), patch.object(urllib.request, "urlopen", urlopen):
            out = ss.OpenAITransport().call("gpt-6-luna", "RULE", "PROMPT", 321, schema=tp.SCHEMA)
        return out, seen

    def message(self, *content, **top):
        return dict({"status": "completed", "output": [{"type": "message", "content": list(content)}],
                     "usage": {"input_tokens": 100, "output_tokens": 7, "input_tokens_details": {"cached_tokens": 30, "cache_write_tokens": 10}}}, **top)

    def test_payload_and_completed_answer(self):
        (text, usage, stop), seen = self.call(self.message({"type": "output_text", "text": '{"proposals":[]}'}))
        req, timeout = seen[0]
        body = json.loads(req.data)
        self.assertEqual(body, {"model": "gpt-6-luna", "instructions": "RULE", "input": "PROMPT", "max_output_tokens": 321, "store": False,
                                "reasoning": {"effort": "medium"}, "prompt_cache_options": {"mode": "explicit"},
                                "text": {"format": {"type": "json_schema", "name": "task_proposals", "strict": True, "schema": tp.SCHEMA}}})
        self.assertEqual((req.full_url, req.get_method(), req.get_header("Authorization"), len(seen)), (ss.OPENAI_URL, "POST", "Bearer k-test", 1))
        self.assertTrue(timeout and timeout > 0)
        self.assertEqual((text, stop, usage), ('{"proposals":[]}', "end_turn", {"input": 60, "output": 7, "cache_read": 30, "cache_write": 10}))
        bench = ss.load_bench()
        self.assertAlmostEqual(bench.cost_of(usage, "gpt-6-luna"), (100 * 0.10 + 7 * 0.50) * 1e-6, places=12)

    def test_missing_usage_details_refusal_and_incomplete(self):
        (_, usage, _), _ = self.call({"status": "completed", "output": [], "usage": {"input_tokens": 5, "output_tokens": 1}})
        self.assertEqual(usage, {"input": 5, "output": 1, "cache_read": 0, "cache_write": 0})
        (text, _, stop), _ = self.call(self.message({"type": "refusal", "refusal": "no"}))
        self.assertEqual((text, stop), ("", "refusal"))
        (_, _, stop), _ = self.call(self.message({"type": "output_text", "text": "{"}, status="incomplete", incomplete_details={"reason": "max_output_tokens"}))
        self.assertEqual(stop, "max_tokens")
        with self.assertRaises(RuntimeError):  # unfinished is never a success
            self.call(self.message({"type": "output_text", "text": "{}"}, status="failed"))

    def test_run_books_reserve_on_error_without_printing_it(self):
        def boom(req, timeout=None):
            raise OSError("secret-body")

        t = base.Base()
        t.setUp()
        self.addCleanup(t.tmp.cleanup)
        tt.add_tasks(t.db)
        cfg = t.cfg(probe="tasks", conversations=[tt.TC], model="gpt-6-luna", short_sleep=True, max_usd=1.0)
        out, _ = ss.prepare(cfg, t.bench, today=ss.date(2026, 12, 12))
        with patch.dict("os.environ", {"OPENAI_API_KEY": "k"}), patch.object(urllib.request, "urlopen", boom):
            res, rep = ss.run(cfg, out, 1.0, t.bench)
        self.assertEqual((rep["segment_status"], rep["segments_sent"]), ({"call_failed": 1}, 1))
        self.assertNotIn("secret-body", (res / "ledger.json").read_text())


if __name__ == "__main__":
    unittest.main()
