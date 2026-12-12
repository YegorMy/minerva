"""Synthetic tests: a small real SQLite built from the repository migrations, a fake transport, no network, no keys."""
import contextlib, hashlib, io, json, os, sqlite3, stat, tempfile, unittest
from pathlib import Path
from unittest.mock import patch

import shortsleep as ss

MIG = Path(__file__).resolve().parents[2] / "migrations"
CONV = "20261206-100000-aaaa"
SIDE = "20261206-110000-bbbb"
GONE = "20261206-120000-cccc"
DAY = "2026-12-07"


def build_db(path):
    db = sqlite3.connect(path)
    for f in sorted(MIG.glob("0*.sql")):
        db.executescript(f.read_text())
    db.execute("INSERT INTO artifacts(id,space_id,digest,size,blob) VALUES('a1','owner','d',0,'b')")
    db.execute("INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('c1','owner','aluna','x','aluna:session:%s','t','')" % CONV)
    db.execute("INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('c2','owner','aluna','x','aluna:session:%s','t','aluna:session:%s')" % (SIDE, CONV))
    n = [0]

    def ev(conv, ext, line, turn, role, kind, time, text="", data=None, deleted=0, rev=1):
        n[0] += 1
        raw = {"conversation_id": ext, "event_id": line, "turn_id": turn, "role": role, "kind": kind, "time": time}
        if text:
            raw["text"] = text
        if data:
            raw["data"] = data
        body = {"id": f"evt_{n[0]}", "conversation_id": conv, "external_id": line, "role": {"owner": "user", "aluna": "assistant"}.get(role, "system"),
                "kind": "text" if role in ("owner", "aluna") else kind, "occurred_at": time, "parts": [{"kind": "text", "text": text}] if text else []}
        db.execute("INSERT INTO events(id,conversation_id,current_revision,deleted) VALUES(?,?,?,?)", (f"evt_{n[0]}", conv, rev, deleted))
        db.execute("INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) VALUES(?,?,?,?,?,?,'[]')",
                   (f"evt_{n[0]}", rev, "a1", "d", json.dumps(body), json.dumps(raw).encode()))

    def turn(i, owner, aluna, end="turn_completed", end_time=None, start="2026-12-07T09:00:00.000Z", **kw):
        t = f"t{i:04d}"
        base = i * 10
        ev("c1", CONV, f"e{base+1:06d}", t, "owner", "message", start, owner)
        ev("c1", CONV, f"e{base+2:06d}", t, "aluna", "message", start, aluna, data=kw.get("adata"), deleted=kw.get("deleted", 0))
        if end:
            ev("c1", CONV, f"e{base+3:06d}", t, "system", end, end_time or start)

    turn(1, "Masha now leads the club. Saturday we meet at hers.", "Noted.", end_time="2026-12-07T09:01:00.000Z")
    turn(2, "The meeting moved to Sunday.", "Okay, Sunday.", start="2026-12-07T23:30:00.000Z", end_time="2026-12-07T23:31:00.000Z")
    turn(3, "Next day talk about Petya.", "Sure.", start="2026-12-08T00:30:00.000Z")
    turn(4, "UNFINISHED-SECRET", "x", end=None)
    turn(5, "INTERRUPTED-SECRET", "x", end="turn_interrupted")
    turn(6, "PARTIAL-SECRET", "cut", adata={"partial": True})
    ev("c1", CONV, "e000081", "t0008", "system", "wake", "2026-12-07T10:00:00.000Z")  # Aluna answers unasked
    ev("c1", CONV, "e000082", "t0008", "aluna", "message", "2026-12-07T10:00:00.000Z", "AUTONOMOUS-SECRET")
    ev("c1", CONV, "e000083", "t0008", "system", "turn_completed", "2026-12-07T10:01:00.000Z")
    turn(9, "Next week talk about Ivan.", "Fine.", start="2026-12-08T10:00:00.000Z", end="turn_interrupted")
    # a deleted event: the deletion left no revision row behind
    db.execute("INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('c3','owner','aluna','x','aluna:session:%s','t','')" % GONE)
    db.execute("INSERT INTO events(id,conversation_id,current_revision,deleted) VALUES('evt_gone','c3',1,1)")
    ev("c2", SIDE, "e000011", "t0001", "agent", "message", "2026-12-07T09:30:00.000Z", "SIDE-SECRET",
       data={"author": {"participant": "p", "engine": "e", "model": "m"}})
    ev("c2", SIDE, "e000013", "t0001", "system", "turn_completed", "2026-12-07T09:31:00.000Z")

    db.execute("INSERT INTO memory_cards(id,space_id,kind,creator,head) VALUES('card_m','owner','person','aluna',2)")
    db.execute("INSERT INTO memory_cards(id,space_id,kind,creator,head) VALUES('card_e','owner','event','aluna',1)")
    db.execute("""INSERT INTO card_evidence(id,space_id,author,conversation_id,state,source,reason,quote_length)
                  VALUES('cev_1','owner','aluna','c1','verified',?, '',4)""",
               (json.dumps({"kind": "ref", "ref": {"event_id": "evt_1", "revision": 1}, "quote": "Masha"}),))

    def card(cid, rev, title, recorded, lines, pub="published"):
        body = {"publication": pub, "aliases": [], "sources": ["cev_1"], "lines": [{"text": t, "sources": ["cev_1"]} for t in lines], "links": []}
        db.execute("INSERT INTO card_revisions(card_id,revision,author,request_id,digest,title,publication,body,recorded_at) VALUES(?,?,?,?,?,?,?,?,?)",
                   (cid, rev, "aluna", f"{cid}{rev}", "d", title, pub, json.dumps(body), recorded))

    card("card_m", 1, "Masha", "2026-12-07T08:00:00.000Z", ["leads club (old)"])
    card("card_m", 2, "Masha", "2026-12-08T10:00:00.000Z", ["FUTURE-REVISION"])
    card("card_e", 1, "Meeting", "2026-12-08T10:05:00.000Z", ["FUTURE-CARD"])
    db.commit()
    db.close()


class Base(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.db = str(Path(self.tmp.name) / "data" / "minerva.db")
        Path(self.db).parent.mkdir()
        build_db(self.db)
        self.out = str(Path(self.tmp.name) / "out")
        self.bench = ss.load_bench()

    def cfg(self, **kw):
        c = {"short_sleep": False, "model": "claude-haiku-5-5", "max_usd": 0.0, "space": "owner", "timezone": "Europe/London",
             "segment_chars": 24000, "max_output_tokens": 2000, "conversations": [CONV], "days": [DAY],
             "minerva_db": self.db, "output_dir": self.out}
        c.update(kw)
        return c

    def prep(self, **kw):
        return ss.prepare(self.cfg(**kw), self.bench, today=ss.date(2026, 12, 12))


class Prepare(Base):
    def test_selection_and_skips(self):
        out, est = self.prep(conversations=[CONV, SIDE, GONE, "20260101-000000-zzzz"])
        plan = json.loads((out / "plan.json").read_text())
        text = (out / "plan.json").read_text()
        self.assertEqual(est["segments"], 1)
        self.assertEqual(est["turns_per_day"][DAY], 2)  # t0001, t0002; t0003 ends next day, t0009 is not chosen
        for secret in ("UNFINISHED-SECRET", "INTERRUPTED-SECRET", "PARTIAL-SECRET", "DELETED-SECRET", "SIDE-SECRET",
                       "AUTONOMOUS-SECRET", "Petya", "Ivan", "FUTURE"):
            self.assertNotIn(secret, text)
        sk = plan["skipped"]
        for k in ("no_turn_end", "turn_interrupted", "partial_message", "autonomous_turn", "conversation_side",
                  "conversation_absent", "conversation_deleted_event"):
            self.assertEqual(sk.get(k), 1, k)
        self.assertEqual(self.prep(conversations=[CONV], days=["2026-12-08"])[1]["skipped"]["turn_interrupted"], 1)  # its own end day
        seg = plan["segments"][0]
        self.assertEqual([m["author"] for m in seg["messages"]], ["owner", "aluna", "owner", "aluna"])
        self.assertEqual([m["n"] for m in seg["messages"]], [1, 2, 3, 4])
        self.assertEqual(seg["messages"][0]["event_id"], "evt_1")
        self.assertEqual(seg["messages"][0]["revision"], 1)
        self.assertIn("2026-12-07 09:00", seg["prompt"])
        self.assertNotIn("evt_", seg["prompt"])  # provider sees local numbers only
        self.assertGreater(est["usd_reserve"], 0)
        self.assertGreaterEqual(seg["in_tokens_reserve"], len((ss.RULE + seg["prompt"]).encode()))  # UTF-8 bytes are the reserve

    def test_state_at_boundary_and_unknown(self):
        out, est = self.prep(days=["2026-12-06", DAY, "2026-12-08"])
        st = json.loads((out / "state.json").read_text())
        self.assertFalse(st["2026-12-06"]["known"])  # no card history yet: unknown, not empty
        self.assertIsNone(st["2026-12-06"]["cards"])
        cards = st[DAY]["cards"]
        self.assertEqual([c["id"] for c in cards], ["card_m"])
        self.assertEqual(cards[0]["revision"], 1)  # not the later revision
        self.assertEqual(cards[0]["evidence"]["cev_1"]["ref"], {"event_id": "evt_1", "revision": 1})
        self.assertEqual({c["id"]: c["revision"] for c in st["2026-12-08"]["cards"]}, {"card_m": 2, "card_e": 1})
        self.assertEqual(est["state"]["2026-12-06"], "unknown")
        self.assertNotIn("leads club", (out / "plan.json").read_text())  # card text never goes to the provider input

    def test_split_by_whole_turns_and_oversize(self):
        out, est = self.prep(segment_chars=200)
        plan = json.loads((out / "plan.json").read_text())
        self.assertEqual([s["turns"] for s in plan["segments"]], [["t0001"], ["t0002"]])
        out, est = self.prep(segment_chars=100)
        self.assertEqual(est["segments"], 0)
        self.assertEqual(est["skipped"]["oversize_turn"], 2)  # reported, never silently cut
        self.assertEqual(est["turns_per_day"][DAY], 0)  # oversize turns are not packed, so not counted as packed

    def test_reader_is_read_only_and_db_untouched(self):
        before = hashlib.sha256(Path(self.db).read_bytes()).hexdigest()
        self.prep()
        self.assertEqual(before, hashlib.sha256(Path(self.db).read_bytes()).hexdigest())
        db = ss.open_ro(self.db)
        with self.assertRaises(sqlite3.OperationalError):
            db.execute("INSERT INTO tombstones(kind,id,space_id) VALUES('event','x','owner')")
        db.close()

    def test_private_files_and_quiet_console(self):
        cfgfile = Path(self.tmp.name) / "s.toml"
        cfgfile.write_text(f'short_sleep=false\nminerva_db="{self.db}"\noutput_dir="{self.out}"\nconversations=["{CONV}"]\ndays=["2026-12-07"]\n')
        buf = io.StringIO()
        with contextlib.redirect_stdout(buf):
            self.assertEqual(ss.main(["prepare", "--config", str(cfgfile)]), 0)
        for secret in ("Masha", "Sunday", "club"):
            self.assertNotIn(secret, buf.getvalue())
        d = next(Path(self.out).glob("prepared-*"))
        for f in d.iterdir():
            self.assertEqual(stat.S_IMODE(f.stat().st_mode), 0o600)

    def test_unfinished_day_refused(self):
        with self.assertRaises(SystemExit):
            ss.prepare(self.cfg(), self.bench, today=ss.date(2026, 12, 7))


class Config(Base):
    def write(self, extra=""):
        p = Path(self.tmp.name) / "c.toml"
        p.write_text(f'minerva_db="{self.db}"\noutput_dir="{self.out}"\nconversations=["a"]\ndays=["2026-12-07"]\n{extra}')
        return p

    def test_defaults_off_and_example_parses(self):
        c = ss.load_config(self.write())
        self.assertFalse(c["short_sleep"])
        self.assertEqual((c["model"], c["space"], c["timezone"]), ("claude-haiku-5-5", "owner", "Europe/London"))
        ex = Path(__file__).with_name("short-sleep.example.toml").read_text()
        import tomllib
        raw = tomllib.loads(ex)
        self.assertIs(raw["short_sleep"], False)
        self.assertLessEqual(set(raw), ss.KEYS)

    def test_rejections(self):
        with self.assertRaises(SystemExit):
            ss.load_config(self.write("bogus=1\n"))
        with self.assertRaises(SystemExit):
            ss.load_config(self.write('model="claude-opus-5-5"\n'))
        repo_out = ss.REPO / "minerva" / "x"
        with self.assertRaises(SystemExit):
            ss.load_config(self._with_out(repo_out))
        with self.assertRaises(SystemExit):
            ss.load_config(self._with_out(Path(self.db).parent / "out"))

    def _with_out(self, out):
        p = Path(self.tmp.name) / "d.toml"
        p.write_text(f'minerva_db="{self.db}"\noutput_dir="{out}"\nconversations=["a"]\ndays=["2026-12-07"]\n')
        return p


class Fake:
    def __init__(self, answers):
        self.answers, self.calls = list(answers), []

    def call(self, model, system, user, max_tokens):
        self.calls.append((model, system, user, max_tokens))
        a = self.answers.pop(0)
        if isinstance(a, Exception):
            raise a
        text, stop = a if isinstance(a, tuple) else (a, "end_turn")
        return text, {"input": 1000, "output": 100, "cache_read": 0, "cache_write": 0}, stop


def prop(msg, text, kind="person"):
    return {"kind": kind, "subject": "Masha", "change": "leads the club", "occurred": None, "quotes": [{"msg": msg, "text": text}]}


class Run(Base):
    def go(self, answers, short=True, usd=1.0, arg=None, **kw):
        cfg = self.cfg(short_sleep=short, max_usd=usd, **kw)
        out, est = ss.prepare(cfg, self.bench, today=ss.date(2026, 12, 12))
        fake = Fake(answers)
        return out, est, fake, lambda: ss.run(cfg, out, usd if arg is None else arg, self.bench, transport=fake)

    def test_off_never_reaches_provider(self):
        out, est, fake, go = self.go([], short=False)
        with patch.dict(os.environ, {}, clear=True), self.assertRaises(SystemExit):
            go()
        self.assertEqual(fake.calls, [])
        self.assertEqual(est["calls"], 1)  # the local estimate still works while off

    def test_off_default_transport_not_built(self):
        cfg = self.cfg(short_sleep=False, max_usd=1.0)
        out, _ = ss.prepare(cfg, self.bench, today=ss.date(2026, 12, 12))
        with patch.object(ss, "AnthropicTransport", side_effect=AssertionError("built")), self.assertRaises(SystemExit):
            ss.run(cfg, out, 1.0, self.bench)

    def test_limit_gates(self):
        for usd, arg in ((0.0, 0.0), (1.0, None), (1.0, 2.0)):
            out, est, fake, go = self.go([], usd=usd, arg=arg if arg is not None else 0)
            with self.assertRaises(SystemExit):
                go()
            self.assertEqual(fake.calls, [])
        out, est, fake, go = self.go([], usd=est["usd_reserve"] / 2)  # estimate above the agreed limit
        with self.assertRaises(SystemExit):
            go()
        self.assertEqual(fake.calls, [])

    def test_missing_key_stops_before_network(self):
        cfg = self.cfg(short_sleep=True, max_usd=1.0)
        out, _ = ss.prepare(cfg, self.bench, today=ss.date(2026, 12, 12))
        with patch.dict(os.environ, {}, clear=True), self.assertRaises(SystemExit) as e:
            ss.run(cfg, out, 1.0, self.bench)
        self.assertIn("MINERVA_ANTHROPIC_API_KEY", str(e.exception))

    def test_changed_settings_refused_before_network(self):
        out, est, fake, go = self.go([])  # prepared for DAY only
        cfg = self.cfg(short_sleep=True, max_usd=1.0, days=["2026-12-08"])  # the selection changed since prepare
        with self.assertRaises(SystemExit):
            ss.run(cfg, out, 1.0, self.bench, transport=fake)
        self.assertEqual(fake.calls, [])

    def test_tampered_prepared_set_refused(self):
        out, est, fake, go = self.go([])
        p = json.loads((out / "plan.json").read_text())
        p["segments"][0]["prompt"] += " extra"
        (out / "plan.json").write_text(json.dumps(p))
        with self.assertRaises(SystemExit):
            go()
        self.assertEqual(fake.calls, [])

    def test_full_run_verifies_quotes_and_counts_errors(self):
        answer = json.dumps({"proposals": [
            prop(1, "Masha now leads the club."),                      # valid, owner quote
            prop(2, "Noted."),                                          # valid but only Aluna's words
            prop(1, "Masha now runs the club."),                        # paraphrase: not verbatim
            prop(9, "Masha"),                                           # message does not exist
            prop(1, "Masha", kind="task"),                              # not a people/event proposal
            {"kind": "event", "subject": "Meeting", "change": "x", "quotes": []},  # no quotes
            prop(3, "The meeting moved to Sunday.", kind="event"),     # valid event
            prop(4, "Okay, Sunday.", kind="event"),                    # event backed only by Aluna's words
        ]})
        out, est, fake, go = self.go(["```json\n" + answer + "\n```"])
        res, rep = go()
        self.assertEqual(len(fake.calls), 1)
        model, system, user, mt = fake.calls[0]
        self.assertEqual((model, mt), ("claude-haiku-5-5", 2000))
        self.assertNotIn("evt_", user)
        self.assertNotIn("leads club (old)", user + system)  # no card text to the provider
        self.assertEqual(rep["proposals"], 8)
        self.assertEqual(rep["proposals_valid"], 4)
        self.assertEqual(rep["proposals_invalid"], 4)
        self.assertEqual(rep["error_counts"]["quote_not_verbatim"], 1)
        self.assertEqual(rep["error_counts"]["bad_msg_ref"], 1)
        self.assertEqual(rep["error_counts"]["kind"], 1)
        self.assertEqual(rep["error_counts"]["no_quotes"], 1)
        self.assertEqual(rep["only_aluna_quotes"], 2)  # a person and an event, both only Aluna's words
        want = self.bench.cost_of({"input": 1000, "output": 100, "cache_read": 0, "cache_write": 0}, "claude-haiku-5-5")
        self.assertAlmostEqual(rep["cost_usd_estimated"], want, places=9)
        self.assertEqual(rep["tokens"]["input"], 1000)
        props = json.loads((res / "proposals.json").read_text())
        good = [p for p in props if not p["errors"]]
        self.assertEqual(good[0]["sources"], [{"msg": 1, "event_id": "evt_1", "revision": 1, "turn_id": "t0001", "author": "owner"}])
        for f in res.iterdir():
            self.assertEqual(stat.S_IMODE(f.stat().st_mode), 0o600)

    def test_parse_error_and_truncated_output_are_counted(self):
        out, est, fake, go = self.go(["not json"], segment_chars=200)  # two segments
        fake.answers.append(('{"proposals":[', "max_tokens"))
        res, rep = go()
        self.assertEqual(rep["segment_status"], {"parse_error": 1, "truncated_output": 1})
        self.assertEqual(rep["proposals"], 0)  # an empty list is normal, a failure is visible beside it
        ledger = json.loads((res / "ledger.json").read_text())
        self.assertEqual([r["status"] for r in ledger], ["parse_error", "truncated_output"])  # final status, one row each

    def test_no_retry_and_stop_on_failure(self):
        out, est, fake, go = self.go([RuntimeError("503"), "{}"], segment_chars=200)
        res, rep = go()
        self.assertEqual(len(fake.calls), 1)
        self.assertEqual(rep["stopped"], "call_failed")
        self.assertEqual(rep["segments_not_sent"], 1)
        self.assertEqual(rep["segment_status"], {"call_failed": 1})
        self.assertGreater(rep["cost_usd_estimated"], 0)  # unknown usage is booked at the reserve
        self.assertEqual([r["status"] for r in json.loads((res / "ledger.json").read_text())], ["call_failed"])

    def test_budget_checked_before_each_send(self):
        cfg = self.cfg(short_sleep=True, segment_chars=200)
        out, est = ss.prepare(cfg, self.bench, today=ss.date(2026, 12, 12))
        segs = json.loads((out / "plan.json").read_text())["segments"]
        limit = sum(s["usd_reserve"] for s in segs)
        cfg["max_usd"] = limit
        # the first call really costs more than reserved is impossible; emulate a transport that over-reports usage
        fake = Fake(["{\"proposals\":[]}", "{\"proposals\":[]}"])
        orig = fake.call
        fake.call = lambda *a: (lambda t, u, s: (t, dict(u, output=u["output"] * 1000, input=u["input"] * 1000), s))(*orig(*a))
        res, rep = ss.run(cfg, out, limit, self.bench, transport=fake)
        self.assertEqual(len(fake.calls), 1)
        self.assertEqual(rep["stopped"], "limit")


class Subset(Base):
    """run --segments/--max-output-tokens: chosen segments only, new output limit, same prompt and rule."""
    def setup_run(self, usd=1.0, answers=(), **kw):
        cfg = self.cfg(short_sleep=True, max_usd=usd, segment_chars=200, **kw)  # two segments: s001 = t0001, s002 = t0002
        out, est = ss.prepare(cfg, self.bench, today=ss.date(2026, 12, 12))
        return cfg, out, est, Fake(list(answers))

    def test_only_selected_sent_with_new_limit(self):
        cfg, out, est, fake = self.setup_run(answers=[json.dumps({"proposals": []})])
        before = (out / "plan.json").read_bytes()
        plan = json.loads(before)
        res, rep = ss.run(cfg, out, 1.0, self.bench, transport=fake, segments=["s002"], max_output_tokens=16384)
        self.assertEqual(len(fake.calls), 1)
        model, system, user, mt = fake.calls[0]
        self.assertEqual((system, user, mt), (ss.RULE, plan["segments"][1]["prompt"], 16384))
        self.assertEqual([r["segment"] for r in json.loads((res / "ledger.json").read_text())], ["s002"])
        seg = plan["segments"][1]
        self.assertAlmostEqual(rep["reserve_usd_total"], ss.reserve_usd(self.bench, cfg["model"], seg["in_tokens_reserve"], 16384), delta=1e-6)
        self.assertEqual((rep["selected_segments"], rep["max_output_tokens"], rep["source_digest"], rep["segments_prepared"]),
                         (["s002"], 16384, plan["digest"], 1))
        self.assertEqual(before, (out / "plan.json").read_bytes())  # the prepared set is never rewritten

    def test_bad_selection_refused_before_any_call(self):
        cases = [(["s009"], 16384), ([], 16384), (["s001", "s001"], 16384), ([""], 16384),
                 (["s001"], 0), (["s001"], -1), (None, 16384), (["s001"], None)]
        for ids, mt in cases:
            cfg, out, est, fake = self.setup_run()
            with self.subTest(ids=ids, mt=mt), self.assertRaises(SystemExit):
                ss.run(cfg, out, 1.0, self.bench, transport=fake, segments=ids, max_output_tokens=mt)
            self.assertEqual(fake.calls, [])

    def test_new_reserve_over_budget_sends_nothing(self):
        cfg, out, est, fake = self.setup_run()
        cfg["max_usd"] = est["usd_reserve"]  # the budget of the old 2000-token estimate for both segments
        with self.assertRaises(SystemExit):
            ss.run(cfg, out, cfg["max_usd"], self.bench, transport=fake, segments=["s001", "s002"], max_output_tokens=16384)
        self.assertEqual(fake.calls, [])

    def test_old_plan_checks_still_apply(self):
        cfg, out, est, fake = self.setup_run()
        cfg["max_output_tokens"] = 3000  # the config's old max_output_tokens no longer matches the prepared set
        with self.assertRaises(SystemExit):
            ss.run(cfg, out, 1.0, self.bench, transport=fake, segments=["s002"], max_output_tokens=16384)
        self.assertEqual(fake.calls, [])
        cfg, out, est, fake = self.setup_run()
        p = json.loads((out / "plan.json").read_text())
        p["segments"][1]["prompt"] += " extra"
        (out / "plan.json").write_text(json.dumps(p))
        with self.assertRaises(SystemExit):
            ss.run(cfg, out, 1.0, self.bench, transport=fake, segments=["s002"], max_output_tokens=16384)
        self.assertEqual(fake.calls, [])

    def test_failed_call_books_new_reserve(self):
        cfg, out, est, fake = self.setup_run(answers=[RuntimeError("503")])
        res, rep = ss.run(cfg, out, 1.0, self.bench, transport=fake, segments=["s002"], max_output_tokens=16384)
        self.assertEqual(rep["stopped"], "call_failed")
        self.assertAlmostEqual(rep["cost_usd_estimated"], rep["reserve_usd_total"], delta=1e-6)


if __name__ == "__main__":
    unittest.main()
