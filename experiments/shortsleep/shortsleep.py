"""Short-sleep probe: Haiku re-reads finished days of Aluna conversations and proposes people/event card changes.

Not a product and not a background process. Two manual commands (see README.md):
  prepare  local only: read Minerva SQLite read-only, cut segments, estimate size/calls/USD, write a prepared set.
  run      explicit, gated: send the prepared segments to Anthropic Messages, verify quotes, write private results.
Nothing is ever written to memory. Console output has counts only, never message text, answers or secrets.
"""
import argparse, hashlib, json, os, re, sqlite3, sys, time, tomllib, urllib.request
from datetime import date, datetime, timedelta, timezone
from importlib import util
from pathlib import Path
from zoneinfo import ZoneInfo

import task_probe as tp

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[2]  # <repo>/minerva/experiments/shortsleep -> <repo>
FORMAT = "shortsleep/1"
MIN_SCHEMA = 31  # card_revisions
KEYS = {"short_sleep", "model", "max_usd", "minerva_db", "space", "timezone", "conversations", "days",
        "segment_chars", "max_output_tokens", "output_dir", "probe", "task_rule_file"}
SETTING_KEYS = ("model", "space", "timezone", "conversations", "days", "segment_chars", "max_output_tokens")
KINDS = ("person", "event")
END_KINDS = ("turn_completed", "turn_interrupted", "turn_failed")
AUTO_KINDS = ("wake", "engine_turn")  # the engine or a wake began the turn: Aluna speaks unasked
TASK_MODELS = ("claude-haiku-5-5", "claude-sonnet-5-5", "gpt-6-luna")  # tasks probe; cards stays Haiku only
LUNA = "gpt-6-luna"
LUNA_MAX_INPUT = 272000  # above this prompt size gpt-6-luna has another price: refused, not sent
OPENAI_URL = "https://api.openai.com/v1/responses"
WRAP_TOKENS = 200  # margin for Messages framing on top of the UTF-8 byte count; a guess, not a measurement

RULE = """You re-read finished parts of conversations between an owner and an assistant named Aluna.
Propose changes to memory cards about PEOPLE and EVENTS only. Rules:
- Propose only what the messages themselves state: a stable new fact about a person, or an agreement, move, cancellation or outcome of an event.
- An offer or idea is not an agreement. A date in the past is not proof the event happened. Do not state an outcome nobody reported.
- Never propose a card because a name is merely mentioned or frequent. Zero proposals is a normal answer.
- Every proposal needs verbatim quotes copied exactly from the messages, each tagged with the message number [m<N>]. Note who said it.
- Aluna's own words never confirm an event or a stable fact about a person; those need the owner's words.
- You see no cards, no tools and no other context. If a reference such as "her" is unclear, do not guess; skip it.
Answer with one JSON object and nothing else:
{"proposals":[{"kind":"person"|"event","subject":"name or title","change":"what changed or became known, one or two sentences","occurred":"date text as written or null","quotes":[{"msg":<N>,"text":"verbatim"}]}]}"""


# ---- tariffs and cost come from ownerbench; nothing is duplicated here ----
def load_bench():
    spec = util.spec_from_file_location("ownerbench_bench", HERE.parent / "ownerbench" / "bench.py")
    m = util.module_from_spec(spec)
    spec.loader.exec_module(m)
    return m


def reserve_usd(bench, model, in_tokens, out_tokens):  # reserve: highest tier, input billed at the dearest rate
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
         "segment_chars": 24000, "max_output_tokens": 2000, "conversations": [], "days": [], "probe": "cards", "task_rule_file": ""}
    c.update(raw)
    for k in ("minerva_db", "output_dir"):
        if not c.get(k):
            raise SystemExit(f"settings: {k} is required")
        c[k] = str(Path(c[k]).expanduser())
    if not c["conversations"] or not c["days"]:
        raise SystemExit("settings: conversations and days must be non-empty explicit lists")
    if c["probe"] not in ("cards", "tasks"):
        raise SystemExit('settings: probe must be "cards" or "tasks"')
    if c["model"] not in (TASK_MODELS if c["probe"] == "tasks" else TASK_MODELS[:1]):
        raise SystemExit(f"settings: model not supported for probe {c['probe']}: cards = {TASK_MODELS[0]}, tasks = {', '.join(TASK_MODELS)}")
    if c["task_rule_file"]:
        if c["probe"] != "tasks":
            raise SystemExit('settings: task_rule_file needs probe = "tasks"')
        c["task_rule_file"] = str(Path(c["task_rule_file"]).expanduser())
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
    """-> (conversation id or None, status, events). status "ok", or why the whole conversation is left out.
    An event: dict(id, revision, raw, body). A deleted event has lost its revision rows, so its turn boundary is
    gone: the conversation is excluded rather than sending a fragment of a turn."""
    row = db.execute("SELECT id,parent_id,deleted FROM conversations WHERE space_id=? AND provider='aluna' AND external_id=?",
                     (space, "aluna:session:" + journal_id)).fetchone()
    if row is None:
        return None, "absent", []
    cid, parent, deleted = row
    if parent:
        return cid, "side", []
    if deleted:
        return cid, "deleted", []
    out = []
    # tool and memory rows are filtered in SQL: their content is never read here
    for eid, rev, rrev, raw, body in db.execute(
            """SELECT e.id,e.current_revision,r.revision,r.raw,r.body
               FROM events e LEFT JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision
               WHERE e.conversation_id=? AND (r.revision IS NULL
                 OR json_extract(CAST(r.raw AS TEXT),'$.role') IN ('owner','aluna','system','agent'))
               ORDER BY e.id""", (cid,)):
        if rrev is None:
            return cid, "deleted_event", []
        try:
            out.append({"id": eid, "revision": rev, "raw": json.loads(raw), "body": json.loads(body)})
        except ValueError:
            return cid, "unreadable_event", []
    out.sort(key=lambda e: e["raw"].get("event_id", ""))  # journal order: e000001, e000002 ...
    return cid, "ok", out


def message_text(e):
    parts = [p.get("text", "") for p in (e["body"] or {}).get("parts", []) if p.get("kind") == "text"]
    return "\n".join(parts)


def conversation_turns(events, tz):
    """-> [(local day, turn or None, skip reason or None)] in journal order.
    An owner turn starts with the owner's message and has no wake or engine_turn row. It qualifies only if it ends with
    turn_completed and has the owner's message, Aluna's reply and visible text. Any other turn is autonomous and counted
    apart. The day is the local day of the turn's end, or of its last visible row when it never ended."""
    turns, order = {}, []
    for e in events:
        r = e["raw"]
        tid = r.get("turn_id") or ""
        if not tid:
            continue
        if tid not in turns:
            turns[tid] = {"msgs": [], "end": None, "auto": False, "bad": set(), "seen": []}
            order.append(tid)
        t = turns[tid]
        when = parse_time(r["time"])
        t["seen"].append(when)
        role, kind = r.get("role"), r.get("kind")
        if role == "system" and kind in END_KINDS:
            t["end"] = (kind, when)
        elif role == "system" and kind in AUTO_KINDS:
            t["auto"] = True
        elif role == "agent":
            t["bad"].add("agent_message")
        elif role in ("owner", "aluna") and kind == "message":
            if (r.get("data") or {}).get("partial"):
                t["bad"].add("partial_message")
            elif e["revision"] != 1:
                t["bad"].add("revised_event")  # a later revision may postdate the day; skip loudly
            else:
                t["msgs"].append({"event_id": e["id"], "revision": e["revision"], "turn_id": tid,
                                  "author": "owner" if role == "owner" else "aluna",
                                  "time": r.get("time"), "text": message_text(e)})
    out = []
    for tid in order:
        t = turns[tid]
        when = t["end"][1] if t["end"] else max(t["seen"])
        day = when.astimezone(tz).date().isoformat()
        owner = [m for m in t["msgs"] if m["author"] == "owner"]
        if t["auto"] or not owner:
            reason = "autonomous_turn"
        elif t["end"] is None:
            reason = "no_turn_end"
        elif t["end"][0] != "turn_completed":
            reason = t["end"][0]
        elif t["bad"]:
            reason = sorted(t["bad"])[0]
        elif not any(m["author"] == "aluna" for m in t["msgs"]):
            reason = "no_aluna_reply"
        elif any(not m["text"].strip() for m in t["msgs"]):
            reason = "no_visible_text"
        else:
            out.append((day, {"id": tid, "msgs": t["msgs"]}, None))
            continue
        out.append((day, None, reason))
    return out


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
    tasks_mode = cfg.get("probe", "cards") == "tasks"
    segments, skipped, state = [], {}, {}
    per_day = {d: 0 for d in cfg["days"]}  # turns really packed into segments
    try:
        for d in cfg["days"] if not tasks_mode else []:
            state[d] = card_state(db, cfg["space"], day_bounds(d, tz)[1])
        for jid in cfg["conversations"]:  # one conversation at a time
            cid, status, events = conversation_events(db, cfg["space"], jid)
            if status != "ok":
                skipped.setdefault(f"conversation_{status}", []).append(jid)
                continue
            by_day = {}
            for day, t, why in conversation_turns(events, tz):
                if day not in cfg["days"]:  # only the chosen days are counted
                    continue
                if why:
                    skipped.setdefault(why, []).append(jid)
                else:
                    by_day.setdefault(day, []).append(t)
            if tasks_mode:
                areas = tp.areas_by_event(events)
                by_id = {e["id"]: e for e in events}
                for d in cfg["days"]:
                    pack_tasks(db, cfg, bench, tz, jid, d, by_day.get(d, []), areas, by_id, segments, skipped, per_day)
                continue
            for d in cfg["days"]:
                cur, size = [], 0
                for t in by_day.get(d, []):
                    n = sum(len(m["text"]) + 60 for m in t["msgs"])
                    if n > cfg["segment_chars"]:
                        skipped.setdefault("oversize_turn", []).append(f"{jid}/{t['id']}")  # never cut a turn
                        continue
                    if cur and size + n > cfg["segment_chars"]:
                        segments.append(make_segment(bench, cfg, tz, jid, d, len(segments) + 1, cur))
                        cur, size = [], 0
                    cur.append(t)
                    size += n
                    per_day[d] += 1
                if cur:
                    segments.append(make_segment(bench, cfg, tz, jid, d, len(segments) + 1, cur))
    finally:
        db.close()
    plan = {"format": FORMAT, **{k: cfg[k] for k in SETTING_KEYS}, "rule_sha256": rule_sha(cfg),
            "segments": segments, "skipped": {k: len(v) for k, v in skipped.items()}, "skipped_ids": skipped}
    if tasks_mode:  # a cards plan keeps its old shape and digest; a tasks plan names its mode and schema
        plan["probe"], plan["schema_sha256"] = "tasks", hashlib.sha256(tp.SCHEMA_TEXT.encode()).hexdigest()
    plan["digest"] = plan_digest(plan)
    est = {"conversations": len(cfg["conversations"]), "turns_per_day": per_day, "segments": len(segments), "calls": len(segments),
           "chars": sum(s["chars"] for s in segments), "in_tokens_reserve": sum(s["in_tokens_reserve"] for s in segments),
           "output_tokens_max": len(segments) * cfg["max_output_tokens"], "usd_reserve": sum(s["usd_reserve"] for s in segments),
           "skipped": plan["skipped"], "state": {d: ("unknown" if not s["known"] else len(s["cards"])) for d, s in state.items()},
           "note": "token and USD figures are local reserves (UTF-8 bytes plus a fixed margin, ownerbench tariffs at the highest tier); not billed amounts, not a guarantee"}
    if tasks_mode:
        est["probe"] = "tasks"
        est["tasks_included"] = {s["id"]: s["tasks_included"] for s in segments}
        est["tasks_skipped"] = {k: sum(s["tasks_skipped"].get(k, 0) for s in segments) for k in sorted({k for s in segments for k in s["tasks_skipped"]})}
        est["schema_bytes"] = len(tp.SCHEMA_TEXT.encode("utf-8"))
    out = Path(cfg["output_dir"]) / f"prepared-{plan['digest'][:10]}"
    out.mkdir(parents=True, exist_ok=True, mode=0o700)
    for name, obj in (("plan.json", plan), ("state.json", state), ("estimate.json", est)):
        write_private(out / name, obj)
    return out, est


def plan_digest(plan):
    return hashlib.sha256(json.dumps({k: plan[k] for k in plan if k not in ("skipped_ids", "digest")}, sort_keys=True).encode()).hexdigest()


def task_rule(cfg):  # the tasks system rule: the file's exact UTF-8 text, else the built-in one
    f = cfg.get("task_rule_file")
    if not f:
        return tp.RULE
    try:
        text = Path(f).read_bytes().decode("utf-8")
    except (OSError, UnicodeDecodeError):
        raise SystemExit("task_rule_file: cannot read it as UTF-8 text")
    if not text.strip():
        raise SystemExit("task_rule_file: the file is empty")
    return text


def rule_sha(cfg):
    return hashlib.sha256((task_rule(cfg) if cfg.get("probe", "cards") == "tasks" else RULE).encode()).hexdigest()


def pack_tasks(db, cfg, bench, tz, jid, day, turns, areas, by_id, segments, skipped, per_day):
    """Tasks mode: one day of one conversation -> segments of whole turns, split where the conversation's area changes.
    The memory list (tasks open before the fragment's first message) counts toward segment_chars; a turn that does not
    fit with it is skipped and counted, never cut."""
    limit = cfg["segment_chars"]
    cur, size, area, memory = [], 0, None, None

    def flush():
        nonlocal cur
        if cur:
            segments.append(make_task_segment(bench, cfg, tz, jid, day, len(segments) + 1, cur, area, memory))
        cur = []

    for t in turns:
        last = [m for m in t["msgs"] if m["author"] == "aluna"][-1]  # every owner message, only Aluna's last reply
        msgs = []
        for m in t["msgs"]:
            if m["author"] == "owner":  # the stored text parts, by index, for the exact byte span later
                parts = by_id[m["event_id"]]["body"].get("parts", [])
                m = dict(m, parts=[{"index": i, "text": p.get("text", "")} for i, p in enumerate(parts) if p.get("kind") == "text"])
            if m["author"] == "owner" or m["event_id"] == last["event_id"]:
                msgs.append(m)
        a = areas.get(msgs[0]["event_id"])
        if a is None:
            skipped.setdefault("area_unknown", []).append(f"{jid}/{t['id']}")
            continue
        n = sum(len(m["text"]) + 60 for m in msgs)
        if n > limit:
            skipped.setdefault("oversize_turn", []).append(f"{jid}/{t['id']}")
            continue
        if cur and (a != area or size + n > limit):
            flush()
        if not cur:
            area, memory = a, tp.task_snapshot(db, cfg["space"], a, tp.norm_time(msgs[0]["time"]))
            size = len(tp.render_tasks(memory[0])) + 20
            if size + n > limit:
                skipped.setdefault("oversize_with_memory", []).append(f"{jid}/{t['id']}")
                continue
        cur.append((t, msgs))
        size += n
        per_day[day] += 1
    flush()


def make_task_segment(bench, cfg, tz, jid, day, n, turns, area, memory):
    tasks, why = memory
    msgs, k = [], 0
    for t, ms in turns:
        for m in ms:
            k += 1
            m = dict(m, n=k, chars=len(m["text"]))
            msgs.append(m)
    prompt = tp.render_tasks(tasks) + "\n\n" + render(msgs, tz)
    in_reserve = len((task_rule(cfg) + tp.SCHEMA_TEXT + prompt).encode("utf-8")) + WRAP_TOKENS  # the schema is sent too
    return {"id": f"s{n:03d}", "conversation": jid, "day": day, "turns": [t["id"] for t, _ in turns], "area": area,
            "messages": msgs, "tasks": tp.task_map(tasks), "tasks_included": len(tasks), "tasks_skipped": why,
            "prompt": prompt, "chars": len(prompt), "in_tokens_reserve": in_reserve,
            "usd_reserve": reserve_usd(bench, cfg["model"], in_reserve, cfg["max_output_tokens"])}


def make_segment(bench, cfg, tz, jid, day, n, turns):
    msgs, k = [], 0
    for t in turns:
        for m in t["msgs"]:
            k += 1
            msgs.append(dict(m, n=k, chars=len(m["text"])))
    prompt = render(msgs, tz)
    # a UTF-8 byte is never more than one token of a byte-level tokenizer, so the bytes bound the text; WRAP_TOKENS is assumed
    in_reserve = len((RULE + prompt).encode("utf-8")) + WRAP_TOKENS
    return {"id": f"s{n:03d}", "conversation": jid, "day": day, "turns": [t["id"] for t in turns], "messages": msgs,
            "prompt": prompt, "chars": len(prompt), "in_tokens_reserve": in_reserve,
            "usd_reserve": reserve_usd(bench, cfg["model"], in_reserve, cfg["max_output_tokens"])}


def write_private(path, obj):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as f:
        json.dump(obj, f, ensure_ascii=False, indent=1)


# ---- run ----
class AnthropicTransport:  # the only place that touches the network; tests use a fake with the same call()
    def __init__(self):
        import anthropic  # lazy: prepare and off-runs never need it
        self.client = anthropic.Anthropic(api_key=os.environ["MINERVA_ANTHROPIC_API_KEY"], max_retries=0)

    def call(self, model, system, user, max_tokens, schema=None):
        extra = {"output_config": {"format": {"type": "json_schema", "schema": schema}}} if schema else {}
        msg = self.client.messages.create(model=model, max_tokens=max_tokens, system=system,
                                          messages=[{"role": "user", "content": user}], **extra)
        g = lambda k: getattr(msg.usage, k, 0) or 0
        usage = {"input": g("input_tokens"), "output": g("output_tokens"),
                 "cache_read": g("cache_read_input_tokens"), "cache_write": g("cache_creation_input_tokens")}
        return "".join(b.text for b in msg.content if getattr(b, "type", "") == "text"), usage, msg.stop_reason


class OpenAITransport:  # gpt-6-luna, Responses API: exactly one POST, no retry; same call() as AnthropicTransport
    def __init__(self):
        self.key = os.environ["OPENAI_API_KEY"]

    def call(self, model, system, user, max_tokens, schema=None):
        body = {"model": model, "instructions": system, "input": user, "max_output_tokens": max_tokens, "store": False,
                "reasoning": {"effort": "medium"}, "prompt_cache_options": {"mode": "explicit"},
                "text": {"format": {"type": "json_schema", "name": "task_proposals", "strict": True, "schema": schema}}}
        req = urllib.request.Request(OPENAI_URL, data=json.dumps(body).encode("utf-8"), method="POST",
                                     headers={"Authorization": "Bearer " + self.key, "Content-Type": "application/json"})
        with urllib.request.urlopen(req, timeout=600) as resp:  # errors propagate; run books the reserve and records only the type
            r = json.loads(resp.read())
        u = r.get("usage") or {}
        d = u.get("input_tokens_details") or {}
        cached, written = d.get("cached_tokens") or 0, d.get("cache_write_tokens") or 0
        usage = {"input": max((u.get("input_tokens") or 0) - cached - written, 0), "output": u.get("output_tokens") or 0,
                 "cache_read": cached, "cache_write": written}  # cached and written tokens are parts of input_tokens
        parts = [c for o in r.get("output") or [] if o.get("type") == "message" for c in o.get("content") or []]
        text = "".join(c.get("text", "") for c in parts if c.get("type") == "output_text")
        if any(c.get("type") == "refusal" for c in parts):
            return "", usage, "refusal"
        if r.get("status") == "incomplete" and (r.get("incomplete_details") or {}).get("reason") == "max_output_tokens":
            return text, usage, "max_tokens"
        if r.get("status") != "completed":
            raise RuntimeError("response not completed")
        return text, usage, "end_turn"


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


def select_segments(plan, bench, model, ids, max_output_tokens):
    """Chosen segments in original order, each with its reserve at the new output limit. Refuses before any send."""
    if max_output_tokens <= 0:
        raise SystemExit("--max-output-tokens must be a positive integer")
    if not ids or not all(ids) or len(set(ids)) != len(ids):
        raise SystemExit("--segments: give one or more distinct segment ids, comma-separated")
    known = {s["id"] for s in plan["segments"]}
    unknown = sorted(set(ids) - known)
    if unknown:
        raise SystemExit(f"--segments: unknown segment id(s): {', '.join(unknown)}")
    wanted = set(ids)
    return [(s, reserve_usd(bench, model, s["in_tokens_reserve"], max_output_tokens), max_output_tokens)
            for s in plan["segments"] if s["id"] in wanted]


def load_plan(prepared):
    plan = json.loads((Path(prepared) / "plan.json").read_text())
    if plan["digest"] != plan_digest(plan):
        raise SystemExit("prepared set was modified; run prepare again")
    return plan


def run(cfg, prepared, max_usd_arg, bench, transport=None, segments=None, max_output_tokens=None):
    if (segments is None) != (max_output_tokens is None):
        raise SystemExit("--segments and --max-output-tokens must be given together or not at all")
    gate(cfg, max_usd_arg)
    plan = load_plan(prepared)
    tasks_mode = cfg.get("probe", "cards") == "tasks"
    if plan.get("probe", "cards") != cfg.get("probe", "cards"):
        raise SystemExit("prepared set was made for another probe; run prepare again")
    if plan["rule_sha256"] != rule_sha(cfg) or (tasks_mode and plan["schema_sha256"] != hashlib.sha256(tp.SCHEMA_TEXT.encode()).hexdigest()):
        raise SystemExit("prepared set was made with another rule or schema; run prepare again")
    for k in SETTING_KEYS:  # the selection itself: conversations, days, space, timezone, segmenting, output size
        if plan[k] != cfg[k]:
            raise SystemExit(f"prepared set does not match the setting {k}; run prepare again")
    if segments is None:
        jobs = [(s, s["usd_reserve"], plan["max_output_tokens"]) for s in plan["segments"]]
    else:
        jobs = select_segments(plan, bench, cfg["model"], segments, max_output_tokens)
    total = sum(reserve for _, reserve, _ in jobs)
    if total > cfg["max_usd"]:
        raise SystemExit(f"reserve ${total:.4f} exceeds the agreed limit ${cfg['max_usd']}; nothing was sent")
    if not jobs:
        raise SystemExit("prepared set has no segments; nothing to send")
    check_luna_size(cfg, [s for s, _, _ in jobs])
    if transport is None:
        key = "OPENAI_API_KEY" if cfg["model"] == LUNA else "MINERVA_ANTHROPIC_API_KEY"
        if not os.environ.get(key):
            raise SystemExit(f"{key} is not set")
        transport = OpenAITransport() if cfg["model"] == LUNA else AnthropicTransport()
    out = Path(cfg["output_dir"]) / f"run-{datetime.now(timezone.utc).strftime('%Y%m%d-%H%M%S')}-{plan['digest'][:6]}"
    out.mkdir(parents=True, exist_ok=False, mode=0o700)
    spent, proposals, ledger = 0.0, [], []  # ledger: one row per attempted segment, final status and cost
    stopped = None
    t0 = time.time()
    for seg, reserve, mt in jobs:
        if spent + reserve > cfg["max_usd"]:
            stopped = "limit"
            break
        t1 = time.time()
        row = {"segment": seg["id"], "day": seg["day"], "conversation": seg["conversation"], "status": "ok"}
        ledger.append(row)
        try:  # one attempt only, no automatic retry
            if tasks_mode:
                text, usage, stop = transport.call(cfg["model"], task_rule(cfg), seg["prompt"], mt, schema=tp.SCHEMA)
            else:
                text, usage, stop = transport.call(cfg["model"], RULE, seg["prompt"], mt)
        except Exception as e:
            spent += reserve  # unknown usage: book the reserve and stop
            row.update(status="call_failed", error=type(e).__name__, cost_usd=reserve)
            stopped = "call_failed"
            break
        cost = bench.cost_of(usage, cfg["model"])
        spent += cost
        row.update(usage=usage, cost_usd=cost, stop_reason=stop, seconds=round(time.time() - t1, 2))
        with open(out / "answers.jsonl", "a") as f:  # raw answer text: private file, never printed
            f.write(json.dumps({"segment": seg["id"], "text": text}, ensure_ascii=False) + "\n")
        os.chmod(out / "answers.jsonl", 0o600)
        if stop == "max_tokens":
            row["status"] = "truncated_output"  # answer cut at the limit: do not trust a partial JSON
            continue
        if tasks_mode:
            status = check_tasks(text, stop, seg, proposals)
            if status:
                row["status"] = status
            continue
        by_n = {m["n"]: m for m in seg["messages"]}
        try:
            for p in parse_answer(text):
                errs = verify(p, seg)
                only_aluna = not errs and all(by_n[q["msg"]]["author"] == "aluna" for q in p["quotes"])
                proposals.append({"segment": seg["id"], "day": seg["day"], "conversation": seg["conversation"],
                                  "proposal": p, "errors": errs, "note": "only_aluna_quotes" if only_aluna else "",
                                  "sources": sources_of(p, seg) if not errs else []})
        except (ValueError, KeyError, TypeError):
            row["status"] = "parse_error"
    report = build_report(plan, jobs, ledger, proposals, spent, time.time() - t0, stopped, cfg, total)
    write_private(out / "proposals.json", proposals)
    write_private(out / "report.json", report)
    write_private(out / "ledger.json", ledger)
    return out, report


def check_luna_size(cfg, segs):
    if cfg["model"] == LUNA and any(s["in_tokens_reserve"] > LUNA_MAX_INPUT for s in segs):
        raise SystemExit(f"{LUNA}: a prompt reserve is above {LUNA_MAX_INPUT} tokens (another price); nothing was sent")


def parse_windows(plan, text):
    """'s006:23-26,s007:13-16' or 's006' -> [(source segment, first m, last m)] in the order given. Refuses anything unclear."""
    by_id = {s["id"]: s for s in plan["segments"]}
    picks = []
    for item in text.split(","):
        m = re.fullmatch(r"(s\d+)(?::(\d+)-(\d+))?", item)
        if not m or m[1] not in by_id:
            raise SystemExit("--windows: expected known ids like s006 or s006:23-26, comma-separated")
        seg = by_id[m[1]]
        first, last = (int(m[2]), int(m[3])) if m[2] else (seg["messages"][0]["n"], seg["messages"][-1]["n"])
        starts = {t[0]["n"] for t in turn_groups(seg)}
        ends = {t[-1]["n"] for t in turn_groups(seg)}
        if first not in starts or last not in ends or first > last:
            raise SystemExit(f"--windows: {item} does not start and end on whole turns of the segment")
        picks.append((seg, first, last))
    spans = sorted((s["id"], a, b) for s, a, b in picks)
    for (i1, _, b1), (i2, a2, _) in zip(spans, spans[1:]):
        if i1 == i2 and a2 <= b1:
            raise SystemExit("--windows: windows repeat or overlap")
    return picks


def turn_groups(seg):
    groups = {}
    for m in seg["messages"]:
        groups.setdefault(m["turn_id"], []).append(m)
    return list(groups.values())


def variant(cfg, bench, prepared, windows, owner_only=False):
    """Local, no key, no network: a new prepared set from windows of an existing tasks plan, with this config's model and rule.
    Each window keeps the source segment's task block byte for byte and the original m numbers."""
    if cfg["probe"] != "tasks":
        raise SystemExit('variant needs probe = "tasks" in the settings')
    plan = load_plan(prepared)
    if plan.get("probe") != "tasks" or plan["schema_sha256"] != hashlib.sha256(tp.SCHEMA_TEXT.encode()).hexdigest():
        raise SystemExit("source is not a tasks plan with this schema")
    for k in SETTING_KEYS:
        if k != "model" and plan[k] != cfg[k]:
            raise SystemExit(f"source does not match the setting {k}")
    tz, rule, segments = ZoneInfo(cfg["timezone"]), task_rule(cfg), []
    for seg, first, last in parse_windows(plan, windows):
        whole = render(seg["messages"], tz)
        if not seg["prompt"].endswith(whole):
            raise SystemExit("source segment prompt is not its task block plus rendered messages")
        keep = [m for m in seg["messages"] if first <= m["n"] <= last and not (owner_only and m["author"] == "aluna")]
        prompt = seg["prompt"][:len(seg["prompt"]) - len(whole)] + render(keep, tz)
        in_reserve = len((rule + tp.SCHEMA_TEXT + prompt).encode("utf-8")) + WRAP_TOKENS
        segments.append(dict(seg, id=f"v{len(segments) + 1:03d}", source_segment=seg["id"], window=[first, last], messages=keep,
                             turns=[t for t in seg["turns"] if t in {m["turn_id"] for m in keep}], prompt=prompt, chars=len(prompt),
                             in_tokens_reserve=in_reserve, usd_reserve=reserve_usd(bench, cfg["model"], in_reserve, cfg["max_output_tokens"])))
    check_luna_size(cfg, segments)
    new = {"format": FORMAT, **{k: cfg[k] for k in SETTING_KEYS}, "rule_sha256": rule_sha(cfg), "segments": segments,
           "skipped": {}, "probe": "tasks", "schema_sha256": plan["schema_sha256"],
           "variant": {"source_digest": plan["digest"], "owner_only": owner_only,
                       "windows": [{"id": s["id"], "source": s["source_segment"], "window": s["window"]} for s in segments]}}
    new["digest"] = plan_digest(new)
    est = {"probe": "tasks", "model": cfg["model"], "source_digest": plan["digest"], "owner_only": owner_only,
           "segments": len(segments), "calls": len(segments), "chars": sum(s["chars"] for s in segments),
           "in_tokens_reserve": sum(s["in_tokens_reserve"] for s in segments), "output_tokens_max": len(segments) * cfg["max_output_tokens"],
           "usd_reserve": sum(s["usd_reserve"] for s in segments),
           "windows": [{**w, "messages": len(s["messages"]), "usd_reserve": s["usd_reserve"]} for w, s in zip(new["variant"]["windows"], segments)],
           "note": "token and USD figures are local reserves (UTF-8 bytes plus a fixed margin, ownerbench tariffs at the highest tier); not billed amounts, not a guarantee"}
    out = Path(cfg["output_dir"]) / f"prepared-{new['digest'][:10]}"
    out.mkdir(parents=True, exist_ok=True, mode=0o700)
    write_private(out / "plan.json", new)
    write_private(out / "estimate.json", est)
    return out, est


def check_tasks(text, stop, seg, proposals):
    """Tasks mode answer -> proposals (with errors and a local prototype). Returns a failure status or None.
    A refusal, a cut, or text that is not exactly the schema's JSON is a failure, never an empty list."""
    if stop == "refusal":
        return "refused"
    try:
        items = tp.parse_strict(text)
    except ValueError:
        return "parse_error"
    results = [tp.check(p, seg) for p in items]
    tp.mark_conflicts(results)
    for p, (errs, proto) in zip(items, results):
        proposals.append({"segment": seg["id"], "day": seg["day"], "conversation": seg["conversation"], "proposal": p,
                          "errors": errs, "note": "", "prototype": proto})
    return None


def sources_of(p, seg):  # local reconciliation only: exact event + revision per quote
    by_n = {m["n"]: m for m in seg["messages"]}
    return [{"msg": q["msg"], "event_id": by_n[q["msg"]]["event_id"], "revision": by_n[q["msg"]]["revision"],
             "turn_id": by_n[q["msg"]]["turn_id"], "author": by_n[q["msg"]]["author"]} for q in p["quotes"]]


def build_report(plan, jobs, ledger, proposals, spent, seconds, stopped, cfg, total):
    tot = {"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}
    for r in ledger:
        for k, v in r.get("usage", {}).items():
            tot[k] += v
    status = {}
    for r in ledger:
        status[r["status"]] = status.get(r["status"], 0) + 1
    errs = {}
    for p in proposals:
        for e in p["errors"] or ["valid"]:
            errs[e] = errs.get(e, 0) + 1
    rep = {"format": FORMAT, "model": cfg["model"], "source_digest": plan["digest"],
            "selected_segments": [s["id"] for s, _, _ in jobs], "max_output_tokens": jobs[0][2], "reserve_usd_total": round(total, 6),
            "segments_prepared": len(jobs), "segments_sent": len(ledger),
            "segments_not_sent": len(jobs) - len(ledger), "stopped": stopped, "segment_status": status,
            "proposals": len(proposals), "proposals_valid": sum(1 for p in proposals if not p["errors"]),
            "proposals_invalid": sum(1 for p in proposals if p["errors"]), "error_counts": errs,
            "only_aluna_quotes": sum(1 for p in proposals if p["note"]),
            "tokens": tot, "cost_usd_estimated": round(spent, 6), "limit_usd": cfg["max_usd"], "seconds": round(seconds, 2),
            "skipped_in_prepare": plan["skipped"], "note": "costs are estimates from ownerbench tariffs; meaning is judged by hand, outside this tool"}
    if plan.get("variant"):
        rep["variant"] = plan["variant"]  # source digest, windows and owner_only of this comparison input
    if cfg.get("probe", "cards") == "tasks":
        rep["probe"] = "tasks"
        rep["prototypes"] = sum(1 for p in proposals if p["prototype"])
        rep["tasks_included"] = {s["id"]: s["tasks_included"] for s, _, _ in jobs}
    return rep


def main(argv=None):
    ap = argparse.ArgumentParser(prog="shortsleep", description=__doc__.split("\n")[0])
    sub = ap.add_subparsers(dest="cmd", required=True)
    p1 = sub.add_parser("prepare", help="local: select, segment, estimate; no key, no network")
    p1.add_argument("--config", required=True)
    p3 = sub.add_parser("variant", help="local: windows of a tasks plan with this config's model and rule -> a new prepared set; no key, no network")
    p3.add_argument("--config", required=True)
    p3.add_argument("--prepared", required=True, help="source tasks plan directory")
    p3.add_argument("--windows", required=True, help="s006:23-26,s007:13-16 (whole turns, original m numbers) or s006 for a whole segment")
    p3.add_argument("--owner-only", action="store_true", help="drop Aluna's replies, keep original numbering (diagnostic)")
    p2 = sub.add_parser("run", help="gated: send a prepared set to Anthropic (needs short_sleep=true, --max-usd, key)")
    p2.add_argument("--config", required=True)
    p2.add_argument("--prepared", required=True)
    p2.add_argument("--max-usd", type=float, required=True)
    p2.add_argument("--segments", help="send only these prepared segment ids, comma-separated (needs --max-output-tokens)")
    p2.add_argument("--max-output-tokens", type=int, help="output limit for the selected segments (needs --segments)")
    a = ap.parse_args(argv)
    cfg, bench = load_config(a.config), load_bench()
    if a.cmd == "prepare":
        out, est = prepare(cfg, bench)
        print(f"prepared: {out}")
    elif a.cmd == "variant":
        out, est = variant(cfg, bench, a.prepared, a.windows, a.owner_only)
        print(f"prepared: {out}")
    else:
        segs = a.segments.split(",") if a.segments is not None else None
        out, est = run(cfg, a.prepared, a.max_usd, bench, segments=segs, max_output_tokens=a.max_output_tokens)
        print(f"results: {out}")
    print(json.dumps(est if a.cmd != "run" else {k: est[k] for k in ("segments_sent", "proposals", "proposals_valid", "proposals_invalid",
                                                                         "cost_usd_estimated", "stopped")}, sort_keys=True))
    return 0


if __name__ == "__main__":
    sys.exit(main())
