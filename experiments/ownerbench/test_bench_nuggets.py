import contextlib, io, json, tempfile, types, unittest
from pathlib import Path
from unittest.mock import patch
import bench
from test_bench import FakeClient, Stream, Msg, Blk, U, script, logrows

QFILE = """ignored preamble

# q1
Where does the fake owner keep the zebra?
Second line of the question.
- zebra is in the garage
- since 2020

# q2
What colour is the fake kettle?
- red
"""


def judge_stream(text, stop="end_turn"):
    return Stream([], Msg([Blk(type="text", text=text)], stop, U(100, 20)))


def quiet(f, *a, **k):
    with contextlib.redirect_stdout(io.StringIO()):
        return f(*a, **k)


class Base(unittest.TestCase):
    def setUp(self):
        self.d = Path(tempfile.mkdtemp())
        (self.d / "q.md").write_text(QFILE)
        self.cfg = types.SimpleNamespace(minerva="none", store="none", space="owner", max_tool_calls=10, label="N",
                                         log=str(self.d / "log.jsonl"), embedding_config=None, questions=str(self.d / "q.md"),
                                         arms="raw,all", repeat=1, aa="raw", model="claude-sonnet-5-5")
        self.money = bench.Money(self.d / "ledger.jsonl", 5, 30, "claude-sonnet-5-5", "nuggets-answer")
        p = patch.object(bench.Tools, "_run", lambda self, args, req=None, search_params=None: (None, 1))
        p.start(); self.addCleanup(p.stop)

    def rows(self, kind):
        return [r for r in logrows(self.cfg.log) if r["kind"] == kind] if Path(self.cfg.log).exists() else []


class RunTests(Base):
    def test_parse_questions(self):
        qs = bench.parse_questions(QFILE)
        self.assertEqual([q["id"] for q in qs], ["q1", "q2"])
        self.assertEqual(qs[0]["q"], "Where does the fake owner keep the zebra? Second line of the question.")
        self.assertEqual(qs[0]["nuggets"], ["zebra is in the garage", "since 2020"])
        with self.assertRaises(SystemExit): bench.parse_questions("# a\nquestion only\n")
        with self.assertRaises(SystemExit): bench.parse_questions("# a\nq\n- n\n# a\nq\n- n\n")

    def test_run_all_sets_and_resume(self):
        c = FakeClient(script() * 6)  # 2 questions x (raw, all, raw-aa)
        quiet(bench.cmd_nuggets_run, c, self.cfg, self.money)
        rows = self.rows("nug_answer")
        self.assertEqual(len(rows), 6)
        self.assertEqual(sorted({(r["arm_key"], r["arm"]) for r in rows}), [("all", "all"), ("raw", "raw"), ("raw-aa", "raw")])
        self.assertTrue(all(r["label"] == "N" and r["rep"] == 0 for r in rows))
        raw_calls = [kw for kw in c.calls if [t["name"] for t in kw["tools"]] == ["search", "around", "timeline"]]
        self.assertEqual(len(raw_calls), 8)  # 4 raw answers x 2 turns
        for l in (self.d / "ledger.jsonl").read_text().splitlines():
            self.assertEqual(json.loads(l)["stage"], "nuggets-answer")
        c2 = FakeClient(script() * 6)  # same run again: nothing to do
        quiet(bench.cmd_nuggets_run, c2, self.cfg, self.money)
        self.assertEqual(c2.calls, [])
        self.assertEqual(len(self.rows("nug_plan")), 1)  # resume reused the plan, no second record
        self.cfg.repeat = 2  # a different plan under the same label is refused before any call
        c3 = FakeClient(script() * 6)
        with self.assertRaises(SystemExit): quiet(bench.cmd_nuggets_run, c3, self.cfg, self.money)
        self.assertEqual((c3.calls, len(self.rows("nug_answer"))), ([], 6))
        plan = self.rows("nug_plan")[0]
        self.assertEqual((plan["questions"], plan["arm_keys"], plan["reps"]), (["q1", "q2"], ["raw", "all", "raw-aa"], 1))

    def test_run_stops_on_cap(self):
        money = bench.Money(self.d / "l2.jsonl", 0.1, 30, "claude-sonnet-5-5")
        c = FakeClient(script() * 6)
        quiet(bench.cmd_nuggets_run, c, self.cfg, money)
        self.assertEqual((c.calls, self.rows("nug_answer")), ([], []))

    def test_duplicate_arm_keys_refused_before_any_call(self):
        for arms, aa in (("raw,raw", ""), ("raw,raw-aa", "raw")):
            self.cfg.arms, self.cfg.aa = arms, aa
            c = FakeClient(script() * 8)
            with self.assertRaises(SystemExit): quiet(bench.cmd_nuggets_run, c, self.cfg, self.money)
            self.assertEqual(c.calls, [])

    def test_rows_carry_file_order(self):
        quiet(bench.cmd_nuggets_run, FakeClient(script() * 6), self.cfg, self.money)
        self.assertEqual(sorted({(r["q_id"], r["q_index"]) for r in self.rows("nug_answer")}), [("q1", 0), ("q2", 1)])

    def test_no_aa(self):
        self.cfg.aa = ""
        quiet(bench.cmd_nuggets_run, FakeClient(script() * 4), self.cfg, self.money)
        self.assertEqual({r["arm_key"] for r in self.rows("nug_answer")}, {"raw", "all"})


class JudgeTests(Base):
    def test_parse_judge(self):
        self.assertEqual(bench.parse_judge('ok {"covered": [true, false], "unsupported_claims": 2}', 2), ([True, False], 2))
        for bad in ("no json", '{"covered": [true], "unsupported_claims": 0}', '{"covered": [1, 0], "unsupported_claims": 0}',
                    '{"covered": [true, true], "unsupported_claims": -1}', '{"covered": [true, true]}'):
            self.assertIsNone(bench.parse_judge(bad, 2))

    def test_judge_books_stage_and_resumes(self):
        self.cfg.aa = ""
        quiet(bench.cmd_nuggets_run, FakeClient(script() * 4), self.cfg, self.money)  # q1,q2 x raw,all
        jm = bench.Money(self.d / "ledger.jsonl", 5, 30, "claude-haiku-5-5", "nuggets-judge")
        jcfg = types.SimpleNamespace(log=self.cfg.log, label="N", model="claude-haiku-5-5")
        good2, good1 = '{"covered": [true, false], "unsupported_claims": 1}', '{"covered": [true], "unsupported_claims": 0}'
        # answers are in log order: q1 raw, q1 all, q2 raw, q2 all (all-arm ones are generated per question)
        c = FakeClient([judge_stream(good2), judge_stream("garbage", "max_tokens"), judge_stream(good1), judge_stream(good1)])
        quiet(bench.cmd_nuggets_judge, c, jcfg, jm)
        rows = self.rows("nug_judge")
        self.assertEqual([r["ok"] for r in rows], [True, False, True, True])
        self.assertEqual([r["stop_reason"] for r in rows], ["end_turn", "max_tokens", "end_turn", "end_turn"])
        self.assertEqual(rows[0]["covered"], [True, False])
        self.assertEqual(rows[0]["unsupported"], 1)
        self.assertEqual(c.calls[0]["model"], "claude-haiku-5-5")
        self.assertIn("Nuggets:\n1. zebra is in the garage\n2. since 2020", c.calls[0]["messages"][0]["content"])
        stages = [json.loads(l).get("stage") for l in (self.d / "ledger.jsonl").read_text().splitlines()]
        self.assertEqual(stages.count("nuggets-judge"), 4)
        c2 = FakeClient([judge_stream(good2)])  # only the unparsed one is retried
        quiet(bench.cmd_nuggets_judge, c2, jcfg, jm)
        self.assertEqual(len(c2.calls), 1)
        self.assertEqual(len([r for r in self.rows("nug_judge") if r["ok"]]), 4)


def luna_resp(text, finish="stop"):
    return {"choices": [{"message": {"content": text}, "finish_reason": finish}], "usage": {"prompt_tokens": 100, "completion_tokens": 50}}


class LunaTests(Base):
    def setUp(self):
        super().setUp()
        self.cfg.aa = ""
        quiet(bench.cmd_nuggets_run, FakeClient(script() * 4), self.cfg, self.money)  # 4 answers
        self.jcfg = types.SimpleNamespace(log=self.cfg.log, label="N", model="gpt-6-luna")
        self.jm = bench.Money(self.d / "ledger-openai.jsonl", 2, 5, "gpt-6-luna", "nuggets-judge")

    def judge(self, resps, cfg=None, money=None):
        resps = list(resps)
        with patch.object(bench, "openai_post", lambda body: resps.pop(0)):
            quiet(bench.cmd_nuggets_judge, None, cfg or self.jcfg, money or self.jm)

    def test_luna_judge_ok_truncated_and_ledger(self):
        good2, good1 = '{"covered": [true, false], "unsupported_claims": 1}', '{"covered": [true], "unsupported_claims": 0}'
        self.judge([luna_resp(good2), luna_resp("{", "length"), luna_resp(good1), luna_resp(good1)])
        rows = self.rows("nug_judge")
        self.assertEqual([r["ok"] for r in rows], [True, False, True, True])
        self.assertEqual([r["stop_reason"] for r in rows], ["stop", "length", "stop", "stop"])
        self.assertEqual({r["model"] for r in rows}, {"gpt-6-luna"})
        led = [json.loads(l) for l in (self.d / "ledger-openai.jsonl").read_text().splitlines()]
        self.assertEqual([(r["stage"], r["model"]) for r in led], [("nuggets-judge", "gpt-6-luna")] * 4)
        self.assertAlmostEqual(led[0]["cost_usd"], 100 * 0.10e-6 + 50 * 0.50e-6)
        self.assertFalse((self.d / "ledger.jsonl").exists() and "nuggets-judge" in (self.d / "ledger.jsonl").read_text())

    def test_done_set_is_per_judge_model(self):
        good2, good1 = '{"covered": [true, false], "unsupported_claims": 1}', '{"covered": [true], "unsupported_claims": 0}'
        self.judge([luna_resp(good2), luna_resp(good1), luna_resp(good2), luna_resp(good1)])
        hcfg = types.SimpleNamespace(log=self.cfg.log, label="N", model="claude-haiku-5-5")
        hm = bench.Money(self.d / "ledger.jsonl", 5, 30, "claude-haiku-5-5", "nuggets-judge")
        c = FakeClient([judge_stream(good2), judge_stream(good1), judge_stream(good2), judge_stream(good1)])
        quiet(bench.cmd_nuggets_judge, c, hcfg, hm)
        self.assertEqual(len(c.calls), 4)  # Luna's four judgments did not count for Haiku
        self.assertEqual(len(self.rows("nug_judge")), 8)

    def test_report_needs_judge_model_when_several(self):
        judged(self.cfg.log, "q1", "raw", 0, [True])
        put(self.cfg.log, [{"kind": "nug_judge", "label": "N", "q_id": "q1", "arm_key": "raw", "rep": 0, "ok": True,
                            "model": "gpt-6-luna", "covered": [False], "unsupported": 0}])
        with self.assertRaises(SystemExit) as e:
            quiet(bench.cmd_nuggets_report, types.SimpleNamespace(log=self.cfg.log, label="N"))
        self.assertIn("claude-haiku-5-5, gpt-6-luna", str(e.exception))
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            bench.cmd_nuggets_report(types.SimpleNamespace(log=self.cfg.log, label="N", judge_model="gpt-6-luna"))
        self.assertTrue(buf.getvalue().startswith("judge model: gpt-6-luna\n"))
        self.assertIn("mean coverage 0.000", buf.getvalue())

    def test_main_keys_and_run_default_model(self):
        with patch.dict("os.environ", {"MINERVA_ANTHROPIC_API_KEY": "x"}, clear=True):
            with self.assertRaises(SystemExit) as e:
                bench.main(["--workdir", str(self.d), "nuggets-judge", "--label", "N"])
        self.assertIn("OPENAI_API_KEY", str(e.exception))
        seen = {}
        with patch.object(bench, "cmd_nuggets_run", lambda client, cfg, money: seen.update(model=cfg.model)), \
                patch.dict("os.environ", {"MINERVA_ANTHROPIC_API_KEY": "x"}, clear=True), patch("anthropic.Anthropic", create=True):
            bench.main(["--workdir", str(self.d), "nuggets-run", "--label", "N", "--questions", "q.md"])
        self.assertEqual(seen["model"], "claude-haiku-5-5")


def put(log, rows):
    with open(log, "a") as f:
        for r in rows: f.write(json.dumps(r) + "\n")


def judged(log, q, key, rep, covered, uns=0, label="N", idx=None):
    put(log, [{"kind": "nug_answer", "label": label, "q_id": q, "arm_key": key, "rep": rep, "q": "Q" + q,
               "q_index": int(q[1:]) if idx is None else idx,
               "nuggets": ["n"] * len(covered), "answer": f"A-{key}-{q}"},
              {"kind": "nug_judge", "label": label, "q_id": q, "arm_key": key, "rep": rep, "ok": True, "model": "claude-haiku-5-5",
               "covered": covered, "unsupported": uns}])


class ReportTests(Base):
    def plan(self, nq, reps, keys=("raw", "all", "raw-aa")):
        put(self.cfg.log, [{"kind": "nug_plan", "label": "N", "questions": [f"q{i}" for i in range(1, nq + 1)],
                            "arm_keys": list(keys), "reps": reps}])

    def test_wald_thresholds(self):
        W, L = 1, -1
        self.assertEqual(bench.wald([W] * 5)[0], "лучше")
        self.assertEqual(bench.wald([W] * 4)[0], "не решено")
        self.assertEqual(bench.wald([L] + [W] * 5)[0], "не решено")        # 5-1
        self.assertEqual(bench.wald([L] + [W] * 7)[0], "лучше")            # 7-1
        self.assertEqual(bench.wald([L, L] + [W] * 9)[0], "лучше")         # 9-2
        self.assertEqual(bench.wald([L, L] + [W] * 8)[0], "не решено")     # the review's 8-2 example
        self.assertEqual(bench.wald([L, L, L])[0:3], ("не лучше", 0, 3))
        self.assertEqual(bench.wald([W, L, L, L])[0], "не лучше")          # 3 losses, 1 win
        self.assertEqual(bench.wald([W, W, L, L, L])[0], "не решено")      # 3 losses, 2 wins: go on
        self.assertEqual(bench.wald([W, W, L, L, L, L])[0], "не лучше")    # 4 losses, 2 wins
        self.assertEqual(bench.wald([W, W, W, L, L, L, L])[0], "не лучше") # reaches 3-4 only after 4th loss

    def test_report_numbers(self):
        log = self.cfg.log
        self.plan(6, 2)
        for i in range(1, 7):  # six questions, 2 nuggets; all beats raw on q1-q5, tie on q6
            q = f"q{i}"
            judged(log, q, "raw", 0, [True, False])
            judged(log, q, "raw", 1, [False, False])  # raw mean 0.25
            judged(log, q, "raw-aa", 0, [True, False], uns=1)
            judged(log, q, "raw-aa", 1, [True, False], uns=1)
            judged(log, q, "all", 0, [True, True] if i < 6 else [True, False], uns=2)
            judged(log, q, "all", 1, [True, True] if i < 6 else [False, False])  # tie q6 (0.25 vs 0.25)
        judged(log, "q1", "raw", 0, [True, True], label="other")  # other label ignored
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = bench.cmd_nuggets_report(types.SimpleNamespace(log=log, label="N"))
        self.assertEqual(out["all"]["verdict"], "лучше")  # 5-0, one tie
        self.assertEqual(out["all"]["wins"], [f"q{i}" for i in range(1, 6)])
        self.assertEqual(out["all"]["losses"], [])
        self.assertAlmostEqual(out["arm_mean"]["raw"], 0.25)
        self.assertAlmostEqual(out["arm_mean"]["all"], (10 + 0.5 + 0.0) / 12)
        self.assertAlmostEqual(out["aa_diff"], 0.25)
        text = buf.getvalue()
        self.assertIn("all vs raw", text)
        self.assertIn("exceeds A/A: yes", text)
        self.assertNotIn("Qq1", text); self.assertNotIn("A-all", text)  # ids and numbers only, no question/answer text

    def test_report_within_noise_and_losses(self):
        log = self.cfg.log
        self.plan(4, 1, ("raw", "raw-aa", "facts"))
        for i in range(1, 5):  # facts loses every question
            judged(log, f"q{i}", "raw", 0, [True, True]); judged(log, f"q{i}", "raw-aa", 0, [True, True])
            judged(log, f"q{i}", "facts", 0, [True, False])
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            out = bench.cmd_nuggets_report(types.SimpleNamespace(log=log, label="N"))
        self.assertEqual(out["facts"]["verdict"], "не лучше")
        self.assertIn("A/A (raw vs raw-aa): coverage difference 0.000", buf.getvalue())

    def report(self):
        with contextlib.redirect_stdout(io.StringIO()) as buf:
            out = bench.cmd_nuggets_report(types.SimpleNamespace(log=self.cfg.log, label="N"))
        return out, buf.getvalue()

    def test_order_is_file_order_not_judge_order(self):
        log = self.cfg.log
        self.plan(6, 2)
        for i in (2, 3, 4, 5, 6, 1):  # judge rows arrive q2..q6, q1; file outcomes: q1 loses, q2-q6 win
            for rep in (0, 1):
                judged(log, f"q{i}", "raw", rep, [True, True] if i == 1 else [False, False])
                judged(log, f"q{i}", "raw-aa", rep, [False, False])
                judged(log, f"q{i}", "all", rep, [False, False] if i == 1 else [True, True])
        out, _ = self.report()
        self.assertEqual(out["all"]["verdict"], "не решено")  # L,W,W,W,W,W = 5-1; arrival order would give 5-0 "лучше"

    def test_better_needs_to_exceed_aa_noise(self):
        log = self.cfg.log
        self.plan(5, 2)  # 5 wins, 0 losses (Wald: лучше), but arm difference 0.25 < A/A difference 0.5
        for i in range(1, 6):
            judged(log, f"q{i}", "raw", 0, [True, False]); judged(log, f"q{i}", "all", 0, [True, True])
            judged(log, f"q{i}", "raw-aa", 0, [False, False])
            judged(log, f"q{i}", "all", 1, [True, False]) ; judged(log, f"q{i}", "raw", 1, [True, False]); judged(log, f"q{i}", "raw-aa", 1, [False, False])
        out, text = self.report()
        self.assertEqual(out["all"]["verdict"], "не решено (в пределах шума A/A)")
        self.assertIn("decision: не решено (в пределах шума A/A)", text)

    def test_better_with_incomplete_aa_is_provisional(self):
        log = self.cfg.log
        self.plan(5, 1)
        for i in range(1, 6):
            judged(log, f"q{i}", "raw", 0, [False, False]); judged(log, f"q{i}", "all", 0, [True, True])
        out, _ = self.report()  # no A/A at all
        self.assertEqual(out["all"]["verdict"], "лучше (предварительно: A/A неполный)")
        for i in range(1, 6): judged(log, f"q{i}", "raw-aa", 0, [False, False])
        self.assertEqual(self.report()[0]["all"]["verdict"], "лучше")  # complete A/A, difference 1.0 > 0

    def test_question_without_any_answer_is_not_dropped(self):
        log = self.cfg.log  # q1 got no answer in any arm (runtime lost); q2..q6 are 5-0 wins
        self.plan(6, 1)
        for i in range(2, 7):
            judged(log, f"q{i}", "raw", 0, [False, False]); judged(log, f"q{i}", "raw-aa", 0, [False, False])
            judged(log, f"q{i}", "all", 0, [True, True])
        out, _ = self.report()
        self.assertEqual(out["all"]["verdict"], "не решено (неполные данные: 1 единиц без оценки)")

    def test_missing_rep_is_not_dropped(self):
        log = self.cfg.log
        self.plan(5, 2)
        for i in range(1, 6):
            for key, cov in (("raw", [False, False]), ("raw-aa", [False, False]), ("all", [True, True])):
                judged(log, f"q{i}", key, 0, cov)
        out, _ = self.report()  # rep 1 planned but never answered: 5 questions x 1 missing rep
        self.assertEqual(out["all"]["verdict"], "не решено (неполные данные: 5 единиц без оценки)")

    def test_no_plan_is_labelled_provisional(self):
        log = self.cfg.log
        for i in range(1, 6):
            judged(log, f"q{i}", "raw", 0, [False, False]); judged(log, f"q{i}", "raw-aa", 0, [False, False])
            judged(log, f"q{i}", "all", 0, [True, True])
        self.assertEqual(self.report()[0]["all"]["verdict"], "лучше (предварительно: нет плана прогона)")

    def test_duplicate_judge_rows_count_once(self):
        log = self.cfg.log
        judged(log, "q1", "raw", 0, [True, True]); judged(log, "q1", "raw", 0, [False, False], uns=9)
        _, cov, uns, _, _ = bench.nugget_stats(log, "N")
        self.assertEqual((cov["raw"]["q1"], uns["raw"]), ([1.0], [0]))

    def test_incomplete_contrast_gives_no_final_verdict(self):
        log = self.cfg.log
        self.plan(6, 1)  # q1 all is not judged yet; q1 would be a loss; q2-q6 wins
        for i in range(1, 7):
            judged(log, f"q{i}", "raw", 0, [True, True] if i == 1 else [False, False])
            judged(log, f"q{i}", "raw-aa", 0, [False, False])
            if i > 1: judged(log, f"q{i}", "all", 0, [True, True])
        put(log, [{"kind": "nug_answer", "label": "N", "q_id": "q1", "arm_key": "all", "rep": 0, "q_index": 1,
                   "q": "Qq1", "nuggets": ["n", "n"], "answer": "x"}])
        out, text = self.report()
        self.assertEqual(out["all"]["verdict"], "не решено (неполные данные: 1 единиц без оценки)")
        self.assertIn("provisional", text)
        judged_late = [{"kind": "nug_judge", "label": "N", "q_id": "q1", "arm_key": "all", "rep": 0, "ok": True, "model": "claude-haiku-5-5",
                        "covered": [False, False], "unsupported": 0}]
        put(log, judged_late)  # judge completes q1 (a loss): file order L,W,W,W,W,W = 5-1
        self.assertEqual(self.report()[0]["all"]["verdict"], "не решено")

    def test_main_report_needs_no_key(self):
        judged(self.cfg.log, "q1", "raw", 0, [True]); judged(self.cfg.log, "q1", "all", 0, [True])
        with patch.dict("os.environ", clear=True), contextlib.redirect_stdout(io.StringIO()) as buf:
            bench.main(["--workdir", str(self.d), "nuggets-report", "--label", "N"])
        self.assertIn("raw: answers 1", buf.getvalue())

    def test_blind_logs_choice_and_agreement(self):
        log = self.cfg.log
        for i in range(1, 4):
            judged(log, f"q{i}", "raw", 0, [False, False]); judged(log, f"q{i}", "all", 0, [True, True])
        picks = iter(["1", "2", "="])
        shown = []
        def inp(prompt): shown.append(prompt); return next(picks)
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            bench.cmd_nuggets_blind(types.SimpleNamespace(log=log, label="N", n=3, seed=1), inp=inp)
        rows = [r for r in logrows(log) if r["kind"] == "nug_blind"]
        self.assertEqual(len(rows), 3)
        for r in rows:
            self.assertEqual(sorted(r["mapping"].values()), ["all", "raw"])
            self.assertEqual(r["preferred"], r["mapping"].get(r["choice"], "equal"))
        self.assertEqual(rows[2]["preferred"], "equal")
        self.assertNotIn("all", "".join(shown))  # arm names never shown in the prompt
        again = io.StringIO()  # already rated questions are not asked twice
        with contextlib.redirect_stdout(again):
            bench.cmd_nuggets_blind(types.SimpleNamespace(log=log, label="N", n=3, seed=1), inp=lambda p: "1")
        self.assertEqual(len([r for r in logrows(log) if r["kind"] == "nug_blind"]), 3)


if __name__ == "__main__":
    unittest.main()
