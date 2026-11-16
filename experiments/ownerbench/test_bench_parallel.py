import contextlib, io, json, tempfile, threading, time, types, unittest
from pathlib import Path
from unittest.mock import patch
import bench
from test_bench import Stream, Msg, Blk, U, logrows
from test_bench_nuggets import Base, quiet


class ThreadFake:
    """Stateless fake client: safe to call from many threads. Answer = tool turn then final turn; judge = fixed JSON."""
    def __init__(self, gate=None):
        self.messages, self.gate, self.calls, self.lock = self, gate, [], threading.Lock()

    def stream(self, **kw):
        with self.lock:
            self.calls.append(kw)
        if self.gate:
            self.gate.wait(5)
        if "tools" not in kw:  # judge: one boolean per nugget line
            n = kw["messages"][0]["content"].partition("Nuggets:\n")[2].partition("\n\nAnswer:")[0].count("\n") + 1
            text = json.dumps({"covered": [True] * n, "unsupported_claims": 0})
            return Stream([], Msg([Blk(type="text", text=text)], "end_turn", U(100, 20)))
        if len(kw["messages"]) == 1:
            return Stream([], Msg([Blk(type="tool_use", id="t1", name="recall", input={"query": "q"})], "tool_use", U(100, 50)))
        return Stream(["answer"], Msg([Blk(type="text", text="x")], "end_turn", U(300, 20, 1000, 200)))


def report(cfg):
    out = io.StringIO()
    with contextlib.redirect_stdout(out):
        bench.cmd_nuggets_report(cfg)
    return out.getvalue()


class ParallelTests(Base):
    def full_run(self, workers, name):
        cfg = types.SimpleNamespace(**{**vars(self.cfg), "log": str(self.d / name), "workers": workers})
        money = bench.Money(self.d / (name + ".ledger"), 5, 30, "claude-sonnet-5-5", "nuggets-answer")
        quiet(bench.cmd_nuggets_run, ThreadFake(), cfg, money)
        jcfg = types.SimpleNamespace(log=cfg.log, label="N", model="claude-haiku-5-5", workers=workers)
        jmoney = bench.Money(self.d / (name + ".ledger"), 5, 30, "claude-haiku-5-5", "nuggets-judge")
        jc = ThreadFake()
        quiet(bench.cmd_nuggets_judge, jc, jcfg, jmoney)
        return cfg, jc

    def test_workers4_same_as_workers1(self):
        self.cfg.repeat = 2
        c1, _ = self.full_run(1, "one.jsonl")
        c4, jc = self.full_run(4, "four.jsonl")
        units = [(r["q_id"], r["arm_key"], r["rep"]) for r in logrows(c4.log) if r["kind"] == "nug_answer"]
        self.assertEqual(len(units), 12)  # 2 questions x 3 arm keys x 2 reps, each exactly once
        self.assertEqual(len(set(units)), 12)
        judged = [(r["q_id"], r["arm_key"], r["rep"]) for r in logrows(c4.log) if r["kind"] == "nug_judge"]
        self.assertEqual(sorted(judged), sorted(units))
        self.assertEqual(len(jc.calls), 12)
        for l in Path(c4.log).read_text().splitlines():
            json.loads(l)
        self.assertEqual(report(c4), report(c1))
        qids = [r["qid"] for r in logrows(c4.log) if r["kind"] == "nug_answer"]
        self.assertEqual(len(set(qids)), 12)  # qid links tool_call rows to the answer: unique even in the same ms

    def test_cap_stop_prints_once(self):
        cfg = types.SimpleNamespace(**{**vars(self.cfg), "workers": 4})
        money = bench.Money(self.d / "l2.jsonl", 0.1, 30, "claude-sonnet-5-5")
        out = io.StringIO()
        with contextlib.redirect_stdout(out):
            bench.cmd_nuggets_run(ThreadFake(), cfg, money)
        self.assertEqual(out.getvalue().count("STOP:"), 1)
        self.assertEqual(self.rows("nug_answer"), [])

    def test_money_in_flight_reserves(self):
        m = bench.Money(self.d / "l.jsonl", 5, 30, "claude-haiku-5-5")
        r = m.reserve(len(bench.JUDGE_SYSTEM) + 1)
        m.cap = 2.5 * r
        gate, c, errs = threading.Event(), ThreadFake(), []
        c.gate = gate

        def call():
            try:
                bench.judge_call(c, m, "claude-haiku-5-5", "p")
            except bench.CapStop as e:
                errs.append(e)
        ts = [threading.Thread(target=call) for _ in range(4)]
        for t in ts: t.start()
        end = time.time() + 5
        while (len(c.calls) < 2 or len(errs) < 2) and time.time() < end:
            time.sleep(0.01)
        self.assertEqual((len(c.calls), len(errs)), (2, 2))  # 2 reserves fit, the other 2 stop before any call
        self.assertLessEqual(m.session + m.inflight, m.cap)
        gate.set()
        for t in ts: t.join()
        self.assertAlmostEqual(m.inflight, 0)

    def test_reserve_released_after_api_error(self):
        m = bench.Money(self.d / "l.jsonl", 5, 30, "claude-haiku-5-5")
        c = ThreadFake()
        c.stream = lambda **kw: (_ for _ in ()).throw(RuntimeError("api down"))
        with self.assertRaises(RuntimeError):
            bench.judge_call(c, m, "claude-haiku-5-5", "p")
        self.assertAlmostEqual(m.inflight, 0)
        self.assertGreater(m.session, 0)  # the reserve is booked as the cost, as before

    def test_one_runtime_restart(self):
        old = types.SimpleNamespace(closed=True)
        base = types.SimpleNamespace(minerva="m", store="s", embedding_config=None, runtime=old, log=str(self.d / "log.jsonl"), label="N")
        made, barrier = [], threading.Barrier(6)

        def new_runtime(*a, **kw):
            time.sleep(0.05)
            made.append(types.SimpleNamespace(closed=False))
            return made[-1]

        def fake_ask(client, cfg, money, q, quiet=False):
            return cfg.runtime
        got = []

        def unit():
            ucfg = __import__("copy").copy(base)
            ucfg.base = base
            barrier.wait()
            got.append(bench.bench_question(None, ucfg, None, "q", quiet=True))
        with patch.object(bench, "RuntimeClient", new_runtime), patch.object(bench, "ask_question", fake_ask):
            ts = [threading.Thread(target=unit) for _ in range(6)]
            for t in ts: t.start()
            for t in ts: t.join()
        self.assertEqual(len(made), 1)
        self.assertTrue(all(g is made[0] for g in got) and base.runtime is made[0])

    def test_request_lock_is_one_in_flight(self):
        rc = bench.RuntimeClient.__new__(bench.RuntimeClient)
        rc.lock, rc.closed, active, peak = threading.Lock(), False, [0], [0]

        def slow(method, params):
            active[0] += 1; peak[0] = max(peak[0], active[0])
            time.sleep(0.02)
            active[0] -= 1
            return None, 1
        rc._request = slow
        ts = [threading.Thread(target=rc.request, args=("m", {})) for _ in range(5)]
        for t in ts: t.start()
        for t in ts: t.join()
        self.assertEqual(peak[0], 1)

    def test_workers_must_be_positive(self):
        for bad in ("0", "-2"):
            with contextlib.redirect_stderr(io.StringIO()), self.assertRaises(SystemExit):
                bench.main(["nuggets-judge", "--label", "x", "--workers", bad])


if __name__ == "__main__":
    unittest.main()
