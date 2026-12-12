"""Task-transition probe pieces for shortsleep (probe = "tasks"): rule, schema, area, historical task snapshot, local checks.

Pure functions, no network, no writes. The prototypes built here are local dictionaries; nothing in this stand ever calls
memory_note (or any memory write)."""
import json
import re
from datetime import datetime, timezone

RULE = """You re-read a finished part of a conversation between an owner and an assistant named Aluna, and propose changes to the OWNER's tasks.
You see the owner's tasks that were open just before this part (T1, T2, ...) and the messages (m1, m2, ...). Rules:
- Propose a change only when a message from the OWNER directly and unambiguously says it: a task is done (complete), a task is dropped (cancel), or a new task is to be recorded (create). A create needs the owner's own accepted future obligation, or the owner asking that a task be written down for himself; a plain wish, or a request that Aluna or an agent do something, is not enough for create.
- A promise by the owner to do a task later is not a ground for complete or cancel.
- A message from Aluna alone never changes a task. Not enough: Aluna's report that it is done, her own promise or intention, a postponement, a partly done task, a due date that has passed, "check it and close it".
- Cancelling is not completing. Moving a due date does not finish a task.
- Tasks given to an agent or to Aluna are not the owner's tasks: do not create them. Do not create a task for something that is already done or already in the list.
- op: create | complete | cancel. For create: task is 0 and statement says what is still to be done. For complete or cancel: task is the number from the list (1 for T1) and statement is "".
- A number the owner says refers to a list in the conversation, not to T: match it by meaning, and if it is ambiguous or missing, skip it and do not guess.
- msg is the number of the owner's message; quote is copied exactly, character for character, from ONE paragraph of that message; reason is a short ground.
- An empty list is a normal answer. You have no tools and no other context. Do not guess."""

SCHEMA = {
    "type": "object",
    "properties": {"proposals": {"type": "array", "items": {
        "type": "object",
        "properties": {"op": {"type": "string", "enum": ["create", "complete", "cancel"]},
                       "task": {"type": "integer"}, "statement": {"type": "string"}, "msg": {"type": "integer"},
                       "quote": {"type": "string"}, "reason": {"type": "string"}},
        "required": ["op", "task", "statement", "msg", "quote", "reason"], "additionalProperties": False}}},
    "required": ["proposals"], "additionalProperties": False}
SCHEMA_TEXT = json.dumps(SCHEMA, sort_keys=True)  # its bytes are counted in every reserve

OPEN = ("created", "reopened")
FIELDS = {"op", "task", "statement", "msg", "quote", "reason"}


def norm_time(s):
    """-> aware UTC datetime. Stored stamps differ: RFC3339 with 0-9 fraction digits and Z, or 'YYYY-MM-DD HH:MM:SS' (UTC)."""
    s = s.strip().replace(" ", "T", 1)
    if s.endswith("Z"):
        s = s[:-1] + "+00:00"
    d = datetime.fromisoformat(s)
    return d.replace(tzinfo=timezone.utc) if d.tzinfo is None else d.astimezone(timezone.utc)


def areas_by_event(events):
    """{event db id: area id known just before that event, or None}. From the system rows already read, as the harness
    leftArea does: area_select / window_start with raw.data.context_id set the area; area_select with an empty
    context_id is an explicit reset; a context named only by text (older journals) leaves the area unknown."""
    area, out = None, {}
    for e in sorted(events, key=lambda e: e["raw"].get("event_id", "")):
        out[e["id"]] = area
        r = e["raw"]
        d, kind = r.get("data") or {}, r.get("kind")
        if r.get("role") != "system":
            continue
        cid = d.get("context_id")
        if kind in ("area_select", "window_start") and isinstance(cid, str) and cid:
            area = cid
        elif kind == "area_select" and cid == "":
            area = None
        elif isinstance(d.get("context"), str) and (kind == "context" or (kind == "window_start" and d["context"])):
            area = None
    return out


def task_snapshot(db, space, area, at):
    """Owner's open tasks of ONE area as they stood strictly before `at` (aware UTC). -> (tasks, skipped counts).
    Revision, transition and placement are each read as their own latest row before `at`; later edits, moves and closings
    never show. A task with no transition or no placement before `at` is not sent, only counted."""
    tasks, skipped = [], {}
    ids = [r[0] for r in db.execute(
        """SELECT DISTINCT b.id FROM beliefs b JOIN belief_revisions r ON r.belief_id=b.id
           WHERE b.space_id=? AND b.quarantined=0 AND r.record_kind IN ('commitment','plan') ORDER BY b.id""", (space,))]
    for bid in ids:
        revs = [(n, b) for n, b, t in db.execute("SELECT revision,body,recorded_at FROM belief_revisions WHERE belief_id=?", (bid,))
                if norm_time(t) < at]
        if not revs:
            continue  # did not exist yet
        rev, body = max(revs, key=lambda x: x[0])
        body = json.loads(body)
        note = body.get("note") or {}
        if note.get("assignee") != "owner":
            continue
        moves = [(n, s, t) for n, s, t in db.execute("SELECT number,task_status,recorded_at FROM task_transitions WHERE task_id=?", (bid,))
                 if norm_time(t) < at]
        if not moves:
            skipped["no_transition"] = skipped.get("no_transition", 0) + 1  # no movement known: not guessed
            continue
        number, status, _ = max(moves)
        if status not in OPEN:
            continue
        places = [(v, to) for v, to, t in db.execute(
            "SELECT version,to_area_id,recorded_at FROM item_placements WHERE space_id=? AND kind='task' AND item_id=?", (space, bid))
            if norm_time(t) < at]
        if not places:
            skipped["placement_unknown"] = skipped.get("placement_unknown", 0) + 1  # never guessed from today's home
            continue
        if max(places)[1] != area:
            continue
        tasks.append({"id": bid, "revision": rev, "transition": number, "status": status,
                      "statement": body.get("statement", ""), "due": note.get("due") or ""})
    for i, t in enumerate(tasks, 1):
        t["n"] = i
    return tasks, skipped


def render_tasks(tasks):
    if not tasks:
        return "Open tasks of the owner before this part: none."
    # free-text references to other records are replaced by plain markers; nothing is looked up
    lines = [f"T{t['n']} | owner | {t['status']} | due {t['due'] or '-'} | {plain_refs(t['statement'])}" for t in tasks]
    return "Open tasks of the owner before this part:\n" + "\n".join(lines)


def plain_refs(text):
    """Standalone task and note references (bel_/pnote_ + 32 lowercase hex) -> [task] / [note]."""
    text = re.sub(r"\bbel_[0-9a-f]{32}\b", "[task]", text)
    return re.sub(r"\bpnote_[0-9a-f]{32}\b", "[note]", text)


def task_map(tasks):  # local only: short number -> real id, revision, and the area it was read for
    return {f"T{t['n']}": {"id": t["id"], "revision": t["revision"], "transition": t["transition"], "status": t["status"]} for t in tasks}


def parse_strict(text):
    """The answer must be exactly the schema's JSON. No fence stripping, no repair; anything else raises ValueError."""
    obj = json.loads(text)
    if not isinstance(obj, dict) or set(obj) != {"proposals"} or not isinstance(obj["proposals"], list):
        raise ValueError("not the proposals object")
    return obj["proposals"]


def int_of(v):
    return isinstance(v, int) and not isinstance(v, bool)


def check(p, seg):
    """-> (errors, prototype or None) for one proposal against its segment. Errors are reasons, not repairs."""
    if not isinstance(p, dict) or set(p) != FIELDS or p["op"] not in ("create", "complete", "cancel") or not int_of(p["task"]) \
            or not int_of(p["msg"]) or not all(isinstance(p[k], str) for k in ("statement", "quote", "reason")):
        return ["schema"], None
    errs = []
    if p["op"] == "create":
        if p["task"] != 0 or not p["statement"].strip():
            errs.append("create_shape")
    else:
        t = seg["tasks"].get(f"T{p['task']}")
        if t is None:
            errs.append("task_unknown")
        elif t["status"] not in OPEN:
            errs.append("bad_transition")
        if p["statement"] != "":
            errs.append("statement_on_change")
    m = next((m for m in seg["messages"] if m["n"] == p["msg"]), None)
    span = None
    if m is None:
        errs.append("bad_msg_ref")
    elif m["author"] != "owner":
        errs.append("not_owner_message")
    elif not p["quote"].strip():
        errs.append("quote_empty")
    else:
        span = find_span(m, p["quote"])
        if span is None:
            errs.append("quote_not_in_one_part")
    if errs:
        return errs, None
    source = {"kind": "ref", "ref": {"event_id": m["event_id"], "revision": m["revision"]}, "quote": p["quote"],
              "span": dict(span, event_id=m["event_id"], revision=m["revision"])}
    if p["op"] == "create":
        arg = {"action": "create", "context_id": seg["area"], "statement": p["statement"], "record_kind": "commitment", "assignee": "owner"}
    else:
        t = seg["tasks"][f"T{p['task']}"]
        arg = {"action": p["op"], "id": t["id"], "expected_revision": t["revision"]}
    return [], dict(arg, transition_source=source)  # a local sketch of memory_note arguments; never sent anywhere


def find_span(m, quote):
    """Byte span of the first exact occurrence of the quote inside ONE text part of an owner message, else None."""
    q = quote.encode("utf-8")
    for part in m["parts"]:
        raw = part["text"].encode("utf-8")
        i = raw.find(q)
        if i >= 0:
            return {"part_index": part["index"], "utf8_start": i, "utf8_end": i + len(q)}
    return None


def mark_conflicts(results):
    """results: [(errors, prototype)] of one segment, in place. Two proposals that change the same task (one revision) are
    not two ready operations: both lose their prototype and get 'same_task_conflict'."""
    seen = {}
    for i, (errs, proto) in enumerate(results):
        if proto and proto["action"] != "create":
            seen.setdefault(proto["id"], []).append(i)
    for idx in seen.values():
        if len(idx) > 1:
            for i in idx:
                results[i] = (["same_task_conflict"], None)
