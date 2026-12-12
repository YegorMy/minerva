"""Synthetic tests for probe="tasks": same migrations and fake transport as test_shortsleep.py, no network, no keys."""
import json, sqlite3, sys, types, unittest
from pathlib import Path
from unittest.mock import patch

import shortsleep as ss
import task_probe as tp
import test_shortsleep as base

TC = "20261207-100000-tttt"
DAY = "2026-12-07"
MASHA = "Позвоню маме завтра утром."          # Cyrillic: byte offsets differ from character offsets
MILK = "Молоко я купил, закрываем это дело."
BEL = "0123456789abcdef0123456789abcdef"   # synthetic task reference, 32 lowercase hex
NOTE = "fedcba9876543210fedcba9876543210"  # synthetic note reference


def add_tasks(path):
    db = sqlite3.connect(path)
    for c in ("ctx_a", "ctx_b"):
        db.execute("INSERT INTO owner_contexts(id,space_id,name,description) VALUES(?,?,?,'')", (c, "owner", c))
    db.execute("INSERT INTO conversations(id,space_id,provider,origin,external_id,title,parent_id) VALUES('c4','owner','aluna','x',?,'t','')",
               ("aluna:session:" + TC,))
    n = [100]

    def ev(line, turn, role, kind, time, text="", data=None):
        n[0] += 1
        raw = {"conversation_id": TC, "event_id": line, "turn_id": turn, "role": role, "kind": kind, "time": time}
        if data:
            raw["data"] = data
        parts = [{"kind": "text", "text": t} for t in ([text] if isinstance(text, str) and text else text or [])]
        body = {"id": f"evt_{n[0]}", "role": "x", "kind": "text", "parts": parts}
        db.execute("INSERT INTO events(id,conversation_id,current_revision,deleted) VALUES(?,?,1,0)", (f"evt_{n[0]}", "c4"))
        db.execute("INSERT INTO event_revisions(event_id,revision,artifact_id,digest,body,raw,part_raw) VALUES(?,1,'a1','d',?,?,'[]')",
                   (f"evt_{n[0]}", json.dumps(body), json.dumps(raw).encode()))

    def turn(i, start, owners, alumas):
        t = f"t{i:04d}"
        k = i * 10
        for o in owners:
            k += 1
            ev(f"e{k:06d}", t, "owner", "message", start, o)
        for a in alumas:
            k += 1
            ev(f"e{k:06d}", t, "aluna", "message", start, a)
        ev(f"e{k+1:06d}", t, "system", "turn_completed", start)

    ev("e000001", "", "system", "window_start", "2026-12-07T08:00:00.000Z", data={"context_id": "ctx_a", "name": "A"})
    turn(1, "2026-12-07T09:00:00.000Z", [[MASHA, MILK]], ["PRELIM-REPORT", "Записала."])
    ev("e000020", "", "system", "area_select", "2026-12-07T12:00:00.000Z", data={"context_id": "ctx_b", "name": "B"})
    turn(3, "2026-12-07T13:00:00.000Z", ["Сделаю отчёт."], ["Ок."])
    ev("e000040", "", "system", "area_select", "2026-12-07T15:00:00.000Z", data={"context_id": ""})  # explicit reset
    turn(5, "2026-12-07T16:00:00.000Z", ["Что-то без области."], ["Ок."])

    def belief(bid, kind, revs, trans, places, assignee="owner", quarantined=0):
        db.execute("INSERT INTO beliefs(id,space_id,current_revision,quarantined) VALUES(?,?,?,?)", (bid, "owner", len(revs), quarantined))
        for i, (text, when, due) in enumerate(revs, 1):
            note = {"assignee": assignee, **({"due": due} if due else {})}
            db.execute("INSERT INTO belief_revisions VALUES(?,?,?,?,?,?,?,?,?)", (bid, i, json.dumps({"statement": text, "note": note}),
                       "active", "reported", kind, "owner", "aluna", when))
        for i, (rev, st, when) in enumerate(trans, 1):
            db.execute("INSERT INTO task_transitions(task_id,number,belief_revision,task_status,recorded_at) VALUES(?,?,?,?,?)",
                       (bid, i, rev, st, when))
        for i, (to, when) in enumerate(places, 1):
            db.execute("INSERT INTO item_placements(space_id,kind,item_id,version,action,to_area_id,actor,basis,recorded_at) VALUES(?,?,?,?,?,?,?,?,?)",
                       ("owner", "task", bid, i, "created" if i == 1 else "moved", to, "aluna", "{}", when))

    Z = "2026-12-05T10:00:00.123Z"
    belief("b1", "commitment", [("Купить молоко", Z, ""), ("FUTURE-TEXT", "2026-12-08T10:00:00Z", "")],
           [(1, "created", "2026-12-05T10:00:00.000000000Z"), (2, "completed", "2026-12-08T10:00:00.000000000Z")],
           [("ctx_a", "2026-12-05 10:00:00")])
    belief("b2", "plan", [("Позвонить маме", Z, ""), ("Позвонить маме про дачу", "2026-12-06T09:00:00Z", "2026-12-10")],
           [(1, "created", "2026-12-05T10:00:00.000000000Z")],
           [("ctx_a", "2026-12-05 10:00:00"), ("ctx_b", "2026-12-08 10:00:00")])  # moved only later
    belief("b3", "commitment", [("Отчёт", Z, "")], [(1, "created", "2026-12-05T10:00:00.000000000Z")],
           [("ctx_a", "2026-12-05 10:00:00"), ("ctx_b", "2026-12-06 10:00:00")])  # moved before the day
    belief("b4", "commitment", [("agent job", Z, "")], [(1, "created", "2026-12-05T10:00:00.000000000Z")], [("ctx_a", "2026-12-05 10:00:00")], assignee="agent")
    belief("b5", "commitment", [("no home", Z, "")], [(1, "created", "2026-12-05T10:00:00.000000000Z")], [])
    belief("b6", "commitment", [("done", Z, "")], [(1, "created", "2026-12-05T10:00:00.000000000Z"), (1, "completed", "2026-12-06T10:00:00.000000000Z")],
           [("ctx_a", "2026-12-05 10:00:00")])
    belief("b7", "commitment", [("quarantined", Z, "")], [(1, "created", "2026-12-05T10:00:00.000000000Z")], [("ctx_a", "2026-12-05 10:00:00")], quarantined=1)
    belief("b8", "commitment", [("baseline only", Z, "")], [(1, "created", "2026-12-10T10:00:00.000000000Z")], [("ctx_a", "2026-12-05 10:00:00")])
    belief("b9", "commitment", [("born later", "2026-12-08T10:00:00Z", "")], [(1, "created", "2026-12-08T10:00:00.000000000Z")], [("ctx_a", "2026-12-08 10:00:00")])
    belief("c1", "commitment", [(f"Отправить файл bel_{BEL} и заметку pnote_{NOTE} Маше", Z, "")],
           [(1, "created", "2026-12-05T10:00:00.000000000Z")], [("ctx_a", "2026-12-05 10:00:00")])  # sorts after b2: T3
    db.commit()
    db.close()


class Tasks(base.Base):
    def setUp(self):
        super().setUp()
        add_tasks(self.db)

    runs = 0

    def cfg(self, **kw):
        return super().cfg(**{"probe": "tasks", "conversations": [TC], **kw})

    def prepared(self, **kw):
        out, est = self.prep(**kw)
        return out, est, json.loads((out / "plan.json").read_text())

    def test_snapshot_input_and_area_split(self):
        out, est, plan = self.prepared()
        a, b = plan["segments"]
        self.assertEqual((a["area"], b["area"]), ("ctx_a", "ctx_b"))
        self.assertEqual(est["skipped"], {"area_unknown": 1})  # the explicit reset leaves no known area
        self.assertEqual(est["tasks_included"], {"s001": 3, "s002": 1})
        self.assertEqual(a["tasks_skipped"], {"no_transition": 1, "placement_unknown": 1})  # b8 / b5, counted in each segment
        self.assertEqual(est["tasks_skipped"], {"no_transition": 2, "placement_unknown": 2})
        # historical state: b1 still open under its old text, b2 on its latest revision before T, in its old home
        self.assertIn("T1 | owner | created | due - | Купить молоко", a["prompt"])
        self.assertIn("T2 | owner | created | due 2026-12-10 | Позвонить маме про дачу", a["prompt"])
        self.assertIn("T3 | owner | created | due - | Отправить файл [task] и заметку [note] Маше", a["prompt"])
        self.assertNotIn(BEL, a["prompt"] + b["prompt"])  # standalone references never reach the model
        self.assertNotIn(NOTE, a["prompt"] + b["prompt"])
        self.assertIn("T1 | owner | created | due - | Отчёт", b["prompt"])
        for gone in ("FUTURE-TEXT", "agent job", "no home", "done", "quarantined", "baseline", "born later"):
            self.assertNotIn(gone, a["prompt"] + b["prompt"])
        self.assertEqual({k: v["id"] for k, v in a["tasks"].items()}, {"T1": "b1", "T2": "b2", "T3": "c1"})
        self.assertEqual(a["tasks"]["T2"]["revision"], 2)
        # the model sees every owner message and only the last Aluna reply; no ids, versions, history, schema keys
        self.assertEqual([m["author"] for m in a["messages"]], ["owner", "aluna"])
        self.assertNotIn("PRELIM-REPORT", a["prompt"])
        self.assertIn("Записала.", a["prompt"])
        for hidden in ("evt_", "b1", "ctx_", "revision", "completed"):
            self.assertNotIn(hidden, a["prompt"])
        self.assertEqual([p["index"] for p in a["messages"][0]["parts"]], [0, 1])
        self.assertGreaterEqual(a["in_tokens_reserve"], len((tp.RULE + tp.SCHEMA_TEXT + a["prompt"]).encode()))  # schema bytes are reserved

    def test_empty_known_list_and_unknown_time_forms(self):
        out, est, plan = self.prepared(days=["2026-12-06"])  # nothing happened that day: no segments, no crash
        self.assertEqual(est["segments"], 0)
        db = ss.open_ro(self.db)
        at = tp.norm_time("2026-12-05T10:00:00Z")
        tasks, why = tp.task_snapshot(db, "owner", "ctx_a", at)  # the tasks were stored at exactly T: not before it
        self.assertEqual((tasks, why), ([], {}))
        for s in ("2026-12-05 10:00:00", "2026-12-05T10:00:00.123456789Z", "2026-12-05T10:00:00+00:00"):
            self.assertEqual(tp.norm_time(s).tzinfo, ss.timezone.utc)
        db.close()

    def test_cards_plan_unchanged_and_modes_bound(self):
        cards = self.cfg(probe="cards", conversations=[base.CONV])
        out, est = ss.prepare(cards, self.bench, today=ss.date(2026, 12, 12))
        plan = json.loads((out / "plan.json").read_text())
        self.assertNotIn("probe", plan)  # the old plan shape, so its digest is the old one
        out, est, tplan = self.prepared()
        self.assertEqual((tplan["probe"], tplan["schema_sha256"] == ss.hashlib.sha256(tp.SCHEMA_TEXT.encode()).hexdigest()), ("tasks", True))
        fake = Fake([])
        for cfg, prepared in ((self.cfg(short_sleep=True, max_usd=1.0, probe="cards"), out),
                              (dict(cards, short_sleep=True, max_usd=1.0, probe="tasks"), ss.Path(self.out) / f"prepared-{plan['digest'][:10]}")):
            with self.assertRaises(SystemExit):
                ss.run(cfg, prepared, 1.0, self.bench, transport=fake)
        p = json.loads((out / "plan.json").read_text())
        p["schema_sha256"] = "0" * 64  # another schema than the one this code sends
        (out / "plan.json").write_text(json.dumps(p))
        with self.assertRaises(SystemExit):
            ss.run(self.cfg(short_sleep=True, max_usd=1.0), out, 1.0, self.bench, transport=fake)
        self.assertEqual(fake.calls, [])

    def run_with(self, answers, **kw):
        Tasks.runs += 1  # a run directory is named by the second: give every run its own output directory
        cfg = self.cfg(short_sleep=True, max_usd=1.0, output_dir=f"{self.out}{Tasks.runs}", **kw)
        out, est = ss.prepare(cfg, self.bench, today=ss.date(2026, 12, 12))
        fake = Fake(answers)
        return fake, *ss.run(cfg, out, 1.0, self.bench, transport=fake)

    def answer(self, *items):
        return json.dumps({"proposals": [dict(op="complete", task=0, statement="", msg=1, quote="", reason="r") | i for i in items]})

    def test_run_sends_schema_and_checks_proposals(self):
        good = self.answer({"op": "complete", "task": 1, "msg": 1, "quote": "Молоко я купил"},
                           {"op": "create", "task": 0, "statement": "Позвонить маме", "msg": 1, "quote": "Позвоню маме завтра"})
        fake, res, rep = self.run_with([good, self.answer()])
        model, system, user, mt, schema = fake.calls[0]
        self.assertEqual((model, mt, system, schema), ("claude-haiku-5-5", 2000, tp.RULE, tp.SCHEMA))
        self.assertNotIn("belief", user)
        self.assertEqual((rep["segments_sent"], rep["proposals"], rep["proposals_valid"], rep["prototypes"], rep["probe"]), (2, 2, 2, 2, "tasks"))
        want = self.bench.cost_of({"input": 1000, "output": 100, "cache_read": 0, "cache_write": 0}, "claude-haiku-5-5") * 2
        self.assertAlmostEqual(rep["cost_usd_estimated"], want, places=9)
        props = json.loads((res / "proposals.json").read_text())
        done, new = props[0]["prototype"], props[1]["prototype"]
        src = done["transition_source"]
        self.assertEqual({k: done[k] for k in ("action", "id", "expected_revision")}, {"action": "complete", "id": "b1", "expected_revision": 1})
        self.assertEqual(new["context_id"], "ctx_a")
        self.assertEqual({k: new[k] for k in ("action", "record_kind", "assignee")}, {"action": "create", "record_kind": "commitment", "assignee": "owner"})
        for proto in (done, new):
            self.assertNotIn("session_id", proto)
            self.assertNotIn("request_id", proto)
        # span: bytes of the original part, not characters; Cyrillic is two bytes per letter
        sp = src["span"]
        raw = MASHA.encode()
        self.assertEqual((src["kind"], src["ref"], sp["part_index"]), ("ref", {"event_id": sp["event_id"], "revision": 1}, 1))
        self.assertEqual(MILK.encode()[sp["utf8_start"]:sp["utf8_end"]].decode(), "Молоко я купил")
        self.assertEqual(sp["utf8_end"] - sp["utf8_start"], len(src["quote"].encode()))
        self.assertGreater(len(src["quote"].encode()), len(src["quote"]))
        self.assertEqual(new["transition_source"]["span"]["part_index"], 0)
        self.assertEqual(new["transition_source"]["span"]["utf8_end"], len("Позвоню маме завтра".encode()))
        self.assertTrue(raw.startswith("Позвоню маме завтра".encode()))

    def test_refusals_with_reasons(self):
        bad = self.answer(
            {"op": "complete", "task": 1, "msg": 2, "quote": "Записала."},                   # Aluna's message
            {"op": "complete", "task": 7, "msg": 1, "quote": "Молоко"},                      # no such number (not an id either)
            {"op": "complete", "task": 1, "msg": 1, "quote": "Молоко купил"},                # a paraphrase
            {"op": "complete", "task": 1, "msg": 1, "quote": "завтра утром.\nМолоко"},       # across two parts
            {"op": "cancel", "task": 2, "msg": 1, "quote": "Молоко"},                        # b2 once: fine ...
            {"op": "complete", "task": 2, "msg": 1, "quote": "Позвоню"},                     # ... and again: conflict for both
            {"op": "create", "task": 3, "statement": "", "msg": 1, "quote": "Молоко"},       # create needs 0 and text
            {"op": "complete", "task": "1", "msg": 1, "quote": "Молоко"},                    # wrong type
            {"op": "complete", "task": 1, "msg": 1, "quote": ""})                            # empty quote
        fake, res, rep = self.run_with([bad, self.answer()])
        errs = [p["errors"] for p in json.loads((res / "proposals.json").read_text())]
        self.assertEqual(errs, [["not_owner_message"], ["task_unknown"], ["quote_not_in_one_part"], ["quote_not_in_one_part"],
                                ["same_task_conflict"], ["same_task_conflict"], ["create_shape"], ["schema"], ["quote_empty"]])
        self.assertEqual(rep["prototypes"], 0)
        self.assertEqual(rep["error_counts"]["same_task_conflict"], 2)

    def test_failures_are_not_empty_lists(self):
        for text, stop, status in (("not json", "end_turn", "parse_error"), ("```json\n{\"proposals\":[]}\n```", "end_turn", "parse_error"),
                                   ('{"proposals":[],"x":1}', "end_turn", "parse_error"), ('{"proposals":[', "max_tokens", "truncated_output"),
                                   ("", "refusal", "refused")):
            fake, res, rep = self.run_with([(text, stop), self.answer()])
            with self.subTest(text=text):
                self.assertEqual(rep["segment_status"].get(status), 1)
                self.assertEqual(rep["proposals"], 0)
                self.assertEqual(len(fake.calls), 2)  # one call per segment, no retry
        fake, res, rep = self.run_with([self.answer(), self.answer()])
        self.assertEqual((rep["segment_status"], rep["proposals"]), ({"ok": 2}, 0))  # a real empty list is normal

    def test_limit_and_subset_kept(self):
        cfg = self.cfg(short_sleep=True, max_usd=1.0)
        out, est = ss.prepare(cfg, self.bench, today=ss.date(2026, 12, 12))
        cfg["max_usd"] = est["usd_reserve"] / 2
        fake = Fake([])
        with self.assertRaises(SystemExit):
            ss.run(cfg, out, cfg["max_usd"], self.bench, transport=fake)
        cfg["max_usd"] = 1.0
        res, rep = ss.run(cfg, out, 1.0, self.bench, transport=Fake([self.answer()]), segments=["s002"], max_output_tokens=16384)
        self.assertEqual((rep["selected_segments"], rep["max_output_tokens"], rep["tasks_included"]), (["s002"], 16384, {"s002": 1}))
        self.assertEqual(fake.calls, [])

    def test_oversize_with_memory_is_counted_not_cut(self):
        out, est, plan = self.prepared(segment_chars=150)  # turn 1 alone is too long; turn 3 fits alone but not with its memory
        self.assertEqual(est["segments"], 0)
        self.assertEqual(est["skipped"], {"area_unknown": 1, "oversize_turn": 1, "oversize_with_memory": 1})

    def test_sdk_request_shape(self):
        calls = []

        class Client:
            def __init__(self, **kw):
                calls.append(("init", kw))
                self.messages = types.SimpleNamespace(create=lambda **kw: calls.append(("create", kw)) or types.SimpleNamespace(
                    content=[types.SimpleNamespace(type="text", text="{}")], stop_reason="end_turn",
                    usage=types.SimpleNamespace(input_tokens=1, output_tokens=1, cache_read_input_tokens=0, cache_creation_input_tokens=0)))

        with patch.dict(sys.modules, {"anthropic": types.SimpleNamespace(Anthropic=Client)}), patch.dict("os.environ", {"MINERVA_ANTHROPIC_API_KEY": "k"}):
            t = ss.AnthropicTransport()
            t.call("m", "sys", "user", 123, schema=tp.SCHEMA)
            t.call("m", "sys", "user", 123)  # cards call: no output_config
        self.assertEqual(calls[0][1]["max_retries"], 0)
        first, second = calls[1][1], calls[2][1]
        self.assertEqual(first["output_config"], {"format": {"type": "json_schema", "schema": tp.SCHEMA}})
        self.assertEqual((first["max_tokens"], first["system"], first["messages"]), (123, "sys", [{"role": "user", "content": "user"}]))
        self.assertTrue({"tools", "cache_control", "tool_choice"}.isdisjoint(first))
        self.assertNotIn("output_config", second)

    def test_schema_is_constant_and_private_free(self):
        self.assertEqual(set(tp.SCHEMA["properties"]["proposals"]["items"]["required"]), tp.FIELDS)
        self.assertFalse(tp.SCHEMA["properties"]["proposals"]["items"]["additionalProperties"])
        self.assertNotIn("b1", tp.SCHEMA_TEXT)


class Fake(base.Fake):
    def call(self, model, system, user, max_tokens, schema=None):
        self.calls.append((model, system, user, max_tokens, schema))
        a = self.answers.pop(0)
        if isinstance(a, Exception):
            raise a
        text, stop = a if isinstance(a, tuple) else (a, "end_turn")
        return text, {"input": 1000, "output": 100, "cache_read": 0, "cache_write": 0}, stop


if __name__ == "__main__":
    unittest.main()
