"""Short-sleep probe: Haiku re-reads finished days of Aluna conversations and proposes people/event card changes.

Not a product and not a background process. Two manual commands (see README.md):
  prepare  local only: read Minerva SQLite read-only, cut segments, estimate size/calls/USD, write a prepared set.
  run      explicit, gated: send the prepared segments to Anthropic Messages, verify quotes, write private results.
Nothing is ever written to memory. Console output has counts only, never message text, answers or secrets.
"""
import argparse, hashlib, json, os, re, sqlite3, sys, time, tomllib
from datetime import date, datetime, timedelta, timezone
from importlib import util
from pathlib import Path
from zoneinfo import ZoneInfo

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[2]  # <repo>/minerva/experiments/shortsleep -> <repo>
FORMAT = "shortsleep/1"
MIN_SCHEMA = 31  # card_revisions
KEYS = {"short_sleep", "model", "max_usd", "minerva_db", "space", "timezone", "conversations", "days",
        "segment_chars", "max_output_tokens", "output_dir"}
KINDS = ("person", "event")

RULE = """You re-read finished parts of conversations between an owner and an assistant named Aluna.
Propose changes to memory cards about PEOPLE and EVENTS only. Rules:
- Propose only what the messages themselves state: a stable new fact about a person, or an agreement, move, cancellation or outcome of an event.
- An offer or idea is not an agreement. A date in the past is not proof the event happened. Do not state an outcome nobody reported.
- Never propose a card because a name is merely mentioned or frequent. Zero proposals is a normal answer.
- Every proposal needs verbatim quotes copied exactly from the messages, each tagged with the message number [m<N>]. Note who said it.
- You see no cards, no tools and no other context. If a reference such as "her" is unclear, do not guess; skip it.
Answer with one JSON object and nothing else:
{"proposals":[{"kind":"person"|"event","subject":"name or title","change":"what changed or became known, one or two sentences","occurred":"date text as written or null","quotes":[{"msg":<N>,"text":"verbatim"}]}]}"""


# ---- tariffs and cost come from ownerbench; nothing is duplicated here ----
def load_bench():
    spec = util.spec_from_file_location("ownerbench_bench", HERE.parent / "ownerbench" / "bench.py")
    m = util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


def upper_usd(bench, model, in_tokens, out_tokens):  # worst case: highest tier, input billed at the dearest rate
    p_in, p_out, _, p_write = bench.prices(model)
    return in_tokens * max(p_in, p_write) + out_tokens * p_out


# ---- settings ----
def load_config(path):
    with open(path, "rb") as f:
        raw = tomllib.load(f)
    bad = sorted(set(raw) - KEYS)
    if bad:
        raise SystemExit(f"unknown settings keys: {', '.join(bad)}")
    c = {"short_sleep": False, "model": "claude-haiku-5-5", "max_usd": 0.0, "space": "owner", "timezone": "Europe/London",
         "segment_chars": 24000, "max_output_tokens": 2000, "conversations": [], "days": []}
    c.update(raw)
    for k in ("minerva_db", "output_dir"):
        if not c.get(k):
            raise SystemExit(f"settings: {k} is required")
        c[k] = str(Path(c[k]).expanduser())
    if not c["conversations"] or not c["days"]:
        raise SystemExit("settings: conversations and days must be non-empty explicit lists")
    if c["model"] != "claude-haiku-5-5":
        raise SystemExit("settings: only claude-haiku-5-5 is supported in this probe")
    if not isinstance(c["short_sleep"], bool):
        raise SystemExit("settings: short_sleep must be true or false")
    out = Path(c["output_dir"]).resolve()
    db_dir = Path(c["minerva_db"]).resolve().parent
    if out == REPO or REPO in out.parents or out == db_dir or db_dir in out.parents:
        raise SystemExit("settings: output_dir must be outside the repository and the Minerva data directory")
    return c


# ---- read-only Minerva reader ----
def open_ro(path):
    p = Path(path).resolve()
    if not p.is_file():
        raise SystemExit("minerva_db: file not found")
    db = sqlite3.connect(f"file:{p}?mode=ro", uri=True)  # mode=ro, not immutable: WAL stays honoured
    db.execute("PRAGMA query_only=1")
    v = db.execute("PRAGMA user_version").fetchone()[0]
    if v < MIN_SCHEMA:
        raise SystemExit(f"minerva_db: schema {v} is older than {MIN_SCHEMA}")
    return db


def parse_time(s):
    return datetime.fromisoformat(s.replace("Z", "+00:00")).astimezone(timezone.utc)


def day_bounds(day, tz):  # [start, end) of a local day as UTC instants
    d = date.fromisoformat(day)
    a = datetime(d.year, d.month, d.day, tzinfo=tz)
    b = datetime.combine(d + timedelta(days=1), datetime.min.time(), tzinfo=tz)
    return a.astimezone(timezone.utc), b.astimezone(timezone.utc)


def conversation_events(db, space, journal_id):
    """-> (conversation internal id or None, events). An event: dict(id, revision, ordinal, body, raw, deleted)."""
    row = db.execute("SELECT id,parent_id,deleted FROM conversations WHERE space_id=? AND external_id IN (?,?)",
                     (space, journal_id, "aluna:session:" + journal_id)).fetchone()
    if row is None:
        return None, "absent", []
    cid, parent, deleted = row
    if parent or deleted:
        return cid, "side" if parent else "deleted", []
    out = []
    for eid, rev, dele, body, raw, tomb in db.execute(
            """SELECT e.id,e.current_revision,e.deleted,r.body,r.raw,
               EXISTS(SELECT 1 FROM tombstones t WHERE t.kind='event' AND t.id=e.id)
               FROM events e JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
               WHERE e.conversation_id=? ORDER BY e.id""", (cid,)):
        try:
            b, r = json.loads(body), json.loads(bytes(raw))
        except ValueError:
            b, r = None, None
        out.append({"id": eid, "revision": rev, "deleted": bool(dele or tomb), "body": b, "raw": r})
    out.sort(key=lambda e: (e["raw"] or {}).get("event_id", ""))  # journal order: e000001, e000002 ...
    return cid, "ok", out


def message_text(e):
    parts = [p.get("text", "") for p in (e["body"] or {}).get("parts", []) if p.get("kind") == "text"]
    return "\n".join(parts)


def conversation_turns(events):
    """Group journal events by turn. -> (completed turns, skipped reasons list). Only whole, clean turns qualify."""
    turns, skipped, order = {}, [], []
    for e in events:
        r = e["raw"]
        if r is None or e["body"] is None:
            skipped.append("unreadable_event")
            continue
        tid = r.get("turn_id") or ""
        if not tid:
            continue
        if tid not in turns:
            turns[tid] = {"id": tid, "msgs": [], "end": None, "bad": set()}
            order.append(tid)
        t = turns[tid]
        if e["deleted"]:
            t["bad"].add("deleted_event")
            continue
        role, kind = r.get("role"), r.get("kind")
        if role == "system" and kind in ("turn_completed", "turn_interrupted", "turn_failed"):
            t["end"] = (kind, r.get("time"))
        elif role == "agent":
            t["bad"].add("side_message")
        elif role in ("owner", "aluna") and kind == "message":
            if (r.get("data") or {}).get("partial"):
                t["bad"].add("partial_message")
            elif e["revision"] != 1:
                t["bad"].add("revised_event")  # a later revision may postdate the day; skip loudly
            else:
                t["msgs"].append({"event_id": e["id"], "revision": e["revision"], "turn_id": tid,
                                  "author": "owner" if role == "owner" else "aluna",
                                  "time": r.get("time"), "text": message_text(e)})
    done = []
    for tid in order:
        t = turns[tid]
        if t["end"] is None:
            skipped.append("no_turn_end")
        elif t["end"][0] != "turn_completed":
            skipped.append(t["end"][0])
        elif t["bad"]:
            skipped.extend(sorted(t["bad"]))
        elif not t["msgs"] or any(not m["text"].strip() for m in t["msgs"]):
            skipped.append("no_visible_text")
        else:
            done.append({"id": tid, "msgs": t["msgs"], "end_time": t["end"][1]})
    return done, skipped


def card_state(db, space, boundary):
    """Cards as they stood just before `boundary` (UTC). {"known": bool, "cards": [...]}; no history -> unknown."""
    stamp = boundary.strftime("%Y-%m-%dT%H:%M:%S.000Z")
    seen = db.execute("""SELECT count(*) FROM card_revisions v JOIN memory_cards c ON c.id=v.card_id
                         WHERE c.space_id=? AND v.recorded_at<?""", (space, stamp)).fetchone()[0]
    if not seen:
        return {"known": False, "cards": None}
    cards = []
    rows = db.execute("""SELECT c.id,c.kind,coalesce(c.merged_into,''),v.revision,v.title,v.publication,v.body,v.recorded_at
        FROM memory_cards c JOIN card_revisions v ON v.card_id=c.id AND v.revision=
          (SELECT max(revision) FROM card_revisions WHERE card_id=c.id AND recorded_at<?)
        WHERE c.space_id=? AND c.kind IN ('person','event') ORDER BY c.id""", (stamp, space)).fetchall()
    for cid, kind, merged, rev, title, pub, body, rec in rows:
        if pub != "published":
            continue
        b = json.loads(body)
        ev = {}
        for eid in set(b.get("sources", [])) | {s for l in b.get("lines", []) + b.get("links", []) for s in l.get("sources", [])}:
            r = db.execute("SELECT source,state FROM card_evidence WHERE id=? AND space_id=?", (eid, space)).fetchone()
            if r:
                s = json.loads(r[0])
                ev[eid] = {"state": r[1], "ref": s.get("ref"), "quote": s.get("quote"), "span": s.get("span")}
        cards.append({"id": cid, "kind": kind, "revision": rev, "recorded_at": rec, "title": title,
                      "merged_later": bool(merged), "body": b, "evidence": ev})
    return {"known": True, "cards": cards}


# ---- prepare ----
def render(msgs, tz):
    lines = []
    for m in msgs:
        t = parse_time(m["time"]).astimezone(tz).strftime("%Y-%m-%d %H:%M")
        lines.append(f"<<m{m['n']} | {t} | {m['author']}>>\n{m['text']}\n<<end m{m['n']}>>")
    return "\n\n".join(lines)


def prepare(cfg, bench, today=None):
    tz = ZoneInfo(cfg["timezone"])
    today = today or datetime.now(tz).date()
    for d in cfg["days"]:
        if date.fromisoformat(d) >= today:
            raise SystemExit(f"day {d} is not finished yet in {cfg['timezone']}")
    db = open_ro(cfg["minerva_db"])
    segments, skipped, state, per_day = [], {}, {}, {}
    try:
        for d in cfg["days"]:
            state[d] = card_state(db, cfg["space"], day_bounds(d, tz)[1])
        for jid in cfg["conversations"]:  # one conversation at a time
            cid, status, events = conversation_events(db, cfg["space"], jid)
            if status != "ok":
                skipped.setdefault(f"conversation_{status}", []).append(jid)
                continue
            turns, why = conversation_turns(events)
            for w in why:
                skipped.setdefault(w, []).append(jid)
            by_day = {}
            for t in turns:
                by_day.setdefault(parse_time(t["end_time"]).astimezone(tz).date().isoformat(), []).append(t)
            for d in cfg["days"]:
                cur, size = [], 0
                def flush():
                    if cur:
                        segments.append(make_segment(bench, cfg, tz, jid, d, len(segments) + 1, cur))
                for t in by_day.get(d, []):
                    n = sum(len(m["text"]) + 60 for m in t["msgs"])
                    if n > cfg["segment_chars"]:
                        skipped.setdefault("oversize_turn", []).append(f"{jid}/{t['id']}")  # never cut a turn
                        continue
                    if cur and size + n > cfg["segment_chars"]:
                        flush()
                        cur, size = [], 0
                    cur.append(t)
                    size += n
                flush()
                per_day[d] = per_day.get(d, 0) + len(by_day.get(d, []))
    finally:
        db.close()
    plan = {"format": FORMAT, "model": cfg["model"], "space": cfg["space"], "timezone": cfg["timezone"],
            "days": cfg["days"], "conversations": cfg["conversations"], "max_output_tokens": cfg["max_output_tokens"],
            "rule_sha256": hashlib.sha256(RULE.encode()).hexdigest(), "segments": segments,
            "skipped": {k: len(v) for k, v in skipped.items()}, "skipped_ids": skipped}
    plan["digest"] = hashlib.sha256(json.dumps({k: plan[k] for k in plan if k != "skipped_ids"}, sort_keys=True).encode()).hexdigest()
    est = {"conversations": len(cfg["conversations"]), "turns_per_day": per_day, "segments": len(segments), "calls": len(segments),
           "chars": sum(s["chars"] for s in segments), "input_tokens_upper": sum(s["in_tokens_upper"] for s in segments),
           "output_tokens_upper": len(segments) * cfg["max_output_tokens"], "usd_upper": round(sum(s["usd_upper"] for s in segments), 6),
           "skipped": plan["skipped"], "state": {d: ("unknown" if not s["known"] else len(s["cards"])) for d, s in state.items()},
           "note": "USD figures are estimated upper bounds from ownerbench tariffs, not billed amounts"}
    out = Path(cfg["output_dir"]) / f"prepared-{plan['digest'][:10]}"
    out.mkdir(parents=True, exist_ok=True, mode=0o700)
    for name, obj in (("plan.json", plan), ("state.json", state), ("estimate.json", est)):
        write_private(out / name, obj)
    return out, est


def make_segment(bench, cfg, tz, jid, day, n, turns):
    msgs, k = [], 0
    for t in turns:
        for m in t["msgs"]:
            k += 1
            msgs.append(dict(m, n=k, chars=len(m["text"])))
    prompt = render(msgs, tz)
    in_upper = (len(RULE) + len(prompt)) // 2 + 1  # chars/2 over-estimates tokens, as in ownerbench
    return {"id": f"s{n:03d}", "conversation": jid, "day": day, "turns": [t["id"] for t in turns], "messages": msgs,
            "prompt": prompt, "chars": len(prompt), "in_tokens_upper": in_upper,
            "usd_upper": upper_usd(bench, cfg["model"], in_upper, cfg["max_output_tokens"])}


def write_private(path, obj):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as f:
        json.dump(obj, f, ensure_ascii=False, indent=1)


# ---- run ----
class AnthropicTransport:  # the only place that touches the network; tests use a fake with the same call()
    def __init__(self):
        import anthropic  # lazy: prepare and off-runs never need it
        self.client = anthropic.Anthropic(api_key=os.environ["MINERVA_ANTHROPIC_API_KEY"], max_retries=0)

    def call(self, model, system, user, max_tokens):
        msg = self.client.messages.create(model=model, max_tokens=max_tokens, system=system,
                                          messages=[{"role": "user", "content": user}])
        g = lambda k: getattr(msg.usage, k, 0) or 0
        usage = {"input": g("input_tokens"), "output": g("output_tokens"),
                 "cache_read": g("cache_read_input_tokens"), "cache_write": g("cache_creation_input_tokens")}
        return "".join(b.text for b in msg.content if getattr(b, "type", "") == "text"), usage, msg.stop_reason


def gate(cfg, max_usd_arg):
    if not cfg["short_sleep"]:
        raise SystemExit("short_sleep is false: model run is disabled (prepare still works)")
    if not (cfg["max_usd"] > 0 and max_usd_arg and max_usd_arg > 0):
        raise SystemExit("a positive max_usd in settings and --max-usd on the command are both required")
    if abs(cfg["max_usd"] - max_usd_arg) > 1e-9:
        raise SystemExit("--max-usd must equal max_usd in settings")


def parse_answer(text):
    t = text.strip()
    t = re.sub(r"^```(?:json)?\s*|\s*```$", "", t)
    obj = json.loads(t)
    if not isinstance(obj, dict) or not isinstance(obj.get("proposals"), list):
        raise ValueError("no proposals list")
    return obj["proposals"]


def verify(p, seg):
    """Errors for one proposal; [] means every link and quote points at its source message."""
    if not isinstance(p, dict):
        return ["schema"]
    errs = []
    if p.get("kind") not in KINDS:
        errs.append("kind")
    if not isinstance(p.get("subject"), str) or not p["subject"].strip() or not isinstance(p.get("change"), str):
        errs.append("schema")
    qs = p.get("quotes")
    if not isinstance(qs, list) or not qs:
        return errs + ["no_quotes"]
    by_n = {m["n"]: m for m in seg["messages"]}
    for q in qs:
        m = by_n.get(q.get("msg")) if isinstance(q, dict) else None
        if m is None:
            errs.append("bad_msg_ref")
        elif not isinstance(q.get("text"), str) or not q["text"].strip() or q["text"] not in m["text"]:
            errs.append("quote_not_verbatim")
    return sorted(set(errs))


def run(cfg, prepared, max_usd_arg, bench, transport=None):
    gate(cfg, max_usd_arg)
    plan = json.loads((Path(prepared) / "plan.json").read_text())
    body = {k: plan[k] for k in plan if k not in ("skipped_ids", "digest")}
    if plan["digest"] != hashlib.sha256(json.dumps(body, sort_keys=True).encode()).hexdigest():
        raise SystemExit("prepared set was modified; run prepare again")
    if plan["model"] != cfg["model"] or plan["rule_sha256"] != hashlib.sha256(RULE.encode()).hexdigest():
        raise SystemExit("prepared set does not match settings/rule; run prepare again")
    total = sum(s["usd_upper"] for s in plan["segments"])
    if total > cfg["max_usd"]:
        raise SystemExit(f"upper estimate ${total:.4f} exceeds the agreed limit ${cfg['max_usd']}; nothing was sent")
    if not plan["segments"]:
        raise SystemExit("prepared set has no segments; nothing to send")
    if transport is None:
        if not os.environ.get("MINERVA_ANTHROPIC_API_KEY"):
            raise SystemExit("MINERVA_ANTHROPIC_API_KEY is not set")
        transport = AnthropicTransport()
    out = Path(cfg["output_dir"]) / f"run-{datetime.now(timezone.utc).strftime('%Y%m%d-%H%M%S')}-{plan['digest'][:6]}"
    out.mkdir(parents=True, exist_ok=False, mode=0o700)
    spent, ledger, proposals, seg_rows = 0.0, [], [], []
    stopped = None
    t0 = time.time()
    for seg in plan["segments"]:
        if spent + seg["usd_upper"] > cfg["max_usd"]:
            stopped = "limit"
            break
        t1 = time.time()
        row = {"segment": seg["id"], "day": seg["day"], "conversation": seg["conversation"], "status": "ok"}
        try:  # one attempt only, no automatic retry
            text, usage, stop = transport.call(cfg["model"], RULE, seg["prompt"], plan["max_output_tokens"])
        except Exception as e:
            spent += seg["usd_upper"]  # unknown usage: book the upper bound and stop
            row.update(status="call_failed", error=type(e).__name__, cost_usd=seg["usd_upper"])
            seg_rows.append(row)
            stopped = "call_failed"
            break
        cost = bench.cost_of(usage, cfg["model"])
        spent += cost
        row.update(usage=usage, cost_usd=cost, stop_reason=stop, seconds=round(time.time() - t1, 2))
        ledger.append(dict(row))
        with open(out / "answers.jsonl", "a") as f:  # raw answer text: private file, never printed
            f.write(json.dumps({"segment": seg["id"], "text": text}, ensure_ascii=False) + "\n")
        os.chmod(out / "answers.jsonl", 0o600)
        if stop == "max_tokens":
            row["status"] = "truncated_output"  # answer cut at the limit: do not trust a partial JSON
        else:
            try:
                for p in parse_answer(text):
                    errs = verify(p, seg)
                    only_aluna = (not errs and p["kind"] == "person" and
                                  all({m["n"]: m for m in seg["messages"]}[q["msg"]]["author"] == "aluna" for q in p["quotes"]))
                    proposals.append({"segment": seg["id"], "day": seg["day"], "conversation": seg["conversation"],
                                      "proposal": p, "errors": errs, "note": "only_aluna_quotes" if only_aluna else "",
                                      "sources": sources_of(p, seg) if not errs else []})
            except (ValueError, KeyError, TypeError):
                row["status"] = "parse_error"
        seg_rows.append(row)
    report = build_report(plan, seg_rows, proposals, spent, time.time() - t0, stopped, cfg)
    write_private(out / "proposals.json", proposals)
    write_private(out / "report.json", report)
    write_private(out / "ledger.json", ledger)
    return out, report


def sources_of(p, seg):  # local reconciliation only: exact event + revision per quote
    by_n = {m["n"]: m for m in seg["messages"]}
    return [{"msg": q["msg"], "event_id": by_n[q["msg"]]["event_id"], "revision": by_n[q["msg"]]["revision"],
             "turn_id": by_n[q["msg"]]["turn_id"], "author": by_n[q["msg"]]["author"]} for q in p["quotes"]]


def build_report(plan, seg_rows, proposals, spent, seconds, stopped, cfg):
    tot = {"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}
    for r in seg_rows:
        for k, v in r.get("usage", {}).items():
            tot[k] += v
    status = {}
    for r in seg_rows:
        status[r["status"]] = status.get(r["status"], 0) + 1
    errs = {}
    for p in proposals:
        for e in p["errors"] or ["valid"]:
            errs[e] = errs.get(e, 0) + 1
    return {"format": FORMAT, "model": cfg["model"], "segments_prepared": len(plan["segments"]), "segments_sent": len(seg_rows),
            "segments_not_sent": len(plan["segments"]) - len(seg_rows), "stopped": stopped, "segment_status": status,
            "proposals": len(proposals), "proposals_valid": sum(1 for p in proposals if not p["errors"]),
            "proposals_invalid": sum(1 for p in proposals if p["errors"]), "error_counts": errs,
            "only_aluna_quotes": sum(1 for p in proposals if p["note"]),
            "tokens": tot, "cost_usd_estimated": round(spent, 6), "limit_usd": cfg["max_usd"], "seconds": round(seconds, 2),
            "skipped_in_prepare": plan["skipped"], "note": "costs are estimates from ownerbench tariffs; meaning is judged by hand, outside this tool"}


def main(argv=None):
    ap = argparse.ArgumentParser(prog="shortsleep", description=__doc__.split("\n")[0])
    sub = ap.add_subparsers(dest="cmd", required=True)
    p1 = sub.add_parser("prepare", help="local: select, segment, estimate; no key, no network")
    p1.add_argument("--config", required=True)
    p2 = sub.add_parser("run", help="gated: send a prepared set to Anthropic (needs short_sleep=true, --max-usd, key)")
    p2.add_argument("--config", required=True)
    p2.add_argument("--prepared", required=True)
    p2.add_argument("--max-usd", type=float, required=True)
    a = ap.parse_args(argv)
    cfg, bench = load_config(a.config), load_bench()
    if a.cmd == "prepare":
        out, est = prepare(cfg, bench)
        print(f"prepared: {out}")
    else:
        out, est = run(cfg, a.prepared, a.max_usd, bench)
        print(f"results: {out}")
    print(json.dumps(est if a.cmd == "prepare" else {k: est[k] for k in ("segments_sent", "proposals", "proposals_valid", "proposals_invalid",
                                                                         "cost_usd_estimated", "stopped")}, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
