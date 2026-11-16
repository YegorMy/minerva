"""Owner-bench harness: Claude answers from a Minerva store via tools. Single-turn.

Run through the wrapper .hive-workspace/owner-bench/bench (see README.md). Data lives in --workdir, never in this tree.
"""
import argparse, copy, json, os, queue, random, re, subprocess, sys, tempfile, threading, time
import urllib.error, urllib.request
from concurrent.futures import ThreadPoolExecutor
from datetime import date, datetime, timezone
from pathlib import Path
from zoneinfo import ZoneInfo

MODEL = "claude-opus-5-5"
# USD per MTok (input, output, cache read, cache write 5-min); source: claude-api skill shared/models.md
PRICES = {
    "claude-opus-5-5": (4, 20, 0.20, 5),
    "claude-sonnet-5-5": (2, 10, 0.20, 2.50),
    # Haiku 5.5 has two tiers ($0.10/$0.50 up to 100K prompt, $0.50/$2.50 above); we price the >100K tier
    # everywhere (conservative). Cache read 0.1x input, 5-min write 1.25x (model-migration.md, Haiku 5.5 section).
    "claude-haiku-5-5": (0.50, 2.50, 0.05, 0.625),
    "gpt-6-luna": (0.10, 0.50, 0.10, 0.10),  # OpenAI: no cache pricing used, so read/write = input price
}
OPENAI_MODELS = ("gpt-6-luna",)
CLAUDE_MODELS = [m for m in PRICES if m not in OPENAI_MODELS]


def prices(model):
    if model not in PRICES:
        raise ValueError(f"unsupported model {model!r}; allowed: {', '.join(PRICES)}")
    return tuple(p * 1e-6 for p in PRICES[model])  # USD per token: in, out, read, write
MAX_TOKENS = 16000
RESULT_CAP = 16384
ROOT = Path(__file__).resolve().parents[3]  # aluna root (minerva/experiments/ownerbench -> up 3)
DEFAULT_WORKDIR = ROOT / ".hive-workspace" / "owner-bench"
DEFAULT_MINERVA = ROOT / "minerva" / "bin" / "minerva-aa27b53"
SYSTEM = ("You answer the owner's questions about their own history using only the tools provided "
          "({tools}). Today's date (the question date) is {today} (Europe/Moscow); "
          "dates matter, so reason about them explicitly. Cite the handles you were shown, like [h3]. "
          "{handles}"
          "If the memory does not contain the answer, say so plainly. Answer in the language of the question.")
HANDLES_ALL = ("Handles are typed: [hN факт] comes from recall and can be passed to evidence or as `within`; "
               "[hN цитата] comes from search/evidence/around/timeline and can be passed to around or as `within`. ")
HANDLES_RAW = "Handles are quotes [hN цитата]; pass one to around (read the messages next to it) or as `within` to search/timeline. "
SEARCH_NOTE = ("search without `within` is semantic over everything; with `within` it is the same semantic search, "
               "but only inside that conversation (or the conversations behind that record). ")
TOP_NOTE = ("Work top-down: start with recall (the general memory: facts and gists), pick the relevant records, then search/around/timeline "
            "INSIDE them (search needs `within`). ")
HANDLES_TREE = ("Handles are quotes [hN цитата] and tree nodes [hN узел]. Work top-down through the tree: list (root = projects) / open show "
                "nodes (project, workspace, source, day) with counts; pass a node handle to list/open to go deeper. A source node can be "
                "passed as `within` to search/timeline. Open a source or day node to get quote handles for around. ")
ARMS = ("raw", "facts", "all", "top", "tree")
NO_DATE = "дата неизвестна"
WITHIN = {"type": "string", "description": "a handle: [hN цитата] = its conversation, [hN факт] = the conversations that support it"}
NODE = {"type": "string", "description": "a node handle [hN узел] shown by list/open"}
DAY = {"type": "string", "description": "ISO date YYYY-MM-DD (Moscow time) or RFC3339"}
TOOLS = [
    {"name": "recall", "description": ("Semantic search over extracted RECORDS (facts, decisions, plans, notes/retellings) from the "
                                       "owner's chats AND from agent sessions and documents. Returns handles [hN факт] with a date "
                                       "(or 'дата неизвестна') and {record kind, author, source} in braces. Use first for what/when/preferences."),
     "input_schema": {"type": "object", "properties": {"query": {"type": "string"}}, "required": ["query"]}},
    {"name": "evidence", "description": ("For a record handle [hN факт] only: shows the quotes from source messages that "
                                         "support it (each a quote handle)."),
     "input_schema": {"type": "object", "properties": {"handle": {"type": "string"}}, "required": ["handle"]}},
    {"name": "search", "description": ("Search the RAW conversation text (all messages, user and assistant). Returns quote handles "
                                       "[hN цитата] with date and author. Semantic search, natural-language queries. "
                                       "With `within` (a handle) it searches only inside that conversation; optional workspace (CWD path "
                                       "prefix, needs within) narrows it more."),
     "input_schema": {"type": "object", "properties": {"query": {"type": "string"}, "within": WITHIN,
                                                       "workspace": {"type": "string", "description": "absolute CWD path prefix, literal"}},
                                  "required": ["query"]}},
    {"name": "around", "description": ("For a QUOTE handle only: reads that message in full (or a window of it, with byte offsets and total "
                                       "size when clipped) and the messages before and after it in the conversation. Every line is a new quote handle."),
     "input_schema": {"type": "object", "properties": {"handle": {"type": "string"}, "before": {"type": "integer"},
                                                       "after": {"type": "integer"}}, "required": ["handle"]}},
    {"name": "timeline", "description": ("Messages in time order of the conversation (or records) behind `within`, which is REQUIRED; "
                                         "optional workspace (CWD path prefix) and since/until (until excluded) narrow it. Returns quote handles."),
     "input_schema": {"type": "object", "properties": {"within": WITHIN, "workspace": {"type": "string"}, "since": DAY, "until": DAY,
                                                       "limit": {"type": "integer"}}, "required": ["within"]}},
    {"name": "list", "description": ("Children of a tree node: no handle = the root (projects and 'без проекта'), then workspaces, sources "
                                     "(conversations/sessions/documents), days. Metadata only, no message text. Optional provider facet, offset/limit paging."),
     "input_schema": {"type": "object", "properties": {"handle": NODE, "provider": {"type": "string"},
                                                       "offset": {"type": "integer"}, "limit": {"type": "integer"}}}},
    {"name": "open", "description": ("A tree node [hN узел]: its own counts plus a page of children; a source or day node also gives quote "
                                     "handles for its first/last records (use with around) and its record count."),
     "input_schema": {"type": "object", "properties": {"handle": NODE, "provider": {"type": "string"},
                                                       "offset": {"type": "integer"}, "limit": {"type": "integer"}}, "required": ["handle"]}},
]
NODE_TOOLS = ("list", "open")
ARM_TOOLS = {"raw": ("search", "around", "timeline"), "tree": ("search", "around", "timeline") + NODE_TOOLS}
# other arms: all tools except the node tools


def tools_for(arm):
    ts = [t for t in TOOLS if t["name"] in ARM_TOOLS.get(arm, [t["name"] for t in TOOLS if t["name"] not in NODE_TOOLS])]
    if arm == "top":
        ts = [dict(t, description=t["description"] + " In this setup `within` is REQUIRED: first find handles with recall.")
              if t["name"] == "search" else t for t in ts]
    return ts


def system_prompt(today, arm):
    names = ", ".join(t["name"] for t in tools_for(arm))
    handles = (HANDLES_RAW if arm == "raw" else HANDLES_TREE if arm == "tree" else HANDLES_ALL) + SEARCH_NOTE + (TOP_NOTE if arm == "top" else "")
    return SYSTEM.format(today=today, tools=names, handles=handles)


class CapStop(Exception):
    pass


HAIKU_LOW_TIER = (0.10, 0.50, 0.01, 0.125)  # prompt <= 100K tokens; reserve still uses the high tier


def cost_of(u, model=MODEL):
    p_in, p_out, p_read, p_write = prices(model)
    if model == "claude-haiku-5-5" and u["input"] + u["cache_read"] + u["cache_write"] <= 100000:
        p_in, p_out, p_read, p_write = (p * 1e-6 for p in HAIKU_LOW_TIER)
    return u["input"] * p_in + u["output"] * p_out + u["cache_read"] * p_read + u["cache_write"] * p_write


class Money:
    def __init__(self, ledger, cap, total_cap, model=MODEL, stage=None):
        prices(model)
        self.ledger, self.cap, self.total_cap, self.session = Path(ledger), cap, total_cap, 0.0
        self.model, self.stage = model, stage
        self.lock, self.inflight = threading.Lock(), 0.0  # inflight = reserves of calls that are checked but not booked yet

    def committed(self):
        if not self.ledger.exists():
            return 0.0
        return sum(json.loads(l)["cost_usd"] for l in self.ledger.read_text().splitlines() if l.strip())

    def reserve(self, input_chars):  # worst case for one call; chars/2 over-estimates tokens
        _, p_out, _, p_write = prices(self.model)
        return MAX_TOKENS * p_out + (input_chars // 2) * p_write  # worst case: all input billed as cache write

    def check(self, input_chars):
        r = self.reserve(input_chars)
        with self.lock:
            if self.session + self.inflight + r > self.cap:
                raise CapStop(f"session cap ${self.cap} would be exceeded (spent {self.session:.4f} + in flight {self.inflight:.4f} + reserve {r:.4f})")
            if self.committed() + self.inflight + r > self.total_cap:
                raise CapStop(f"total cap ${self.total_cap} would be exceeded (ledger {self.committed():.4f} + in flight {self.inflight:.4f} + reserve {r:.4f})")
            self.inflight += r
        return r

    def book(self, usage, cost, error=False, reserve=0.0):  # reserve = what check() returned for this call: released here
        with self.lock:
            self._book(usage, cost, error, reserve)

    def _book(self, usage, cost, error, reserve):
        self.inflight = max(0.0, self.inflight - reserve)
        self.session += cost
        rec = {"ts": datetime.now(timezone.utc).isoformat(), "input": usage["input"], "output": usage["output"],
               "cache_read": usage["cache_read"], "cache_write": usage["cache_write"], "cost_usd": cost, "model": self.model}
        if self.stage:
            rec["stage"] = self.stage
        if error:
            rec["error"] = True
        self.ledger.parent.mkdir(parents=True, exist_ok=True)
        with open(self.ledger, "a") as f:
            f.write(json.dumps(rec) + "\n")


# ---- Minerva adapters: exact shapes from fixtures/canary-examples.json ----
def stamp(d, k):  # timestamp exactly as given, with its precision
    return d[k] + (f" ~{d[k + '_precision']}" if d.get(k + "_precision") else "")


def source_time_text(d):  # the source's own time when it is no instant: "<day> ~day" or "not after <date>"; else ""
    st = d.get("source_time") or {}
    if not st.get("at"):
        return ""
    if st.get("precision") == "day":
        return st["at"] + " ~day"
    if st.get("precision") == "not_after":
        return "not after " + st["at"][:10]
    return st["at"]


def when(d):  # occurred_at, else valid_from, else source_time, else "" (rendered as NO_DATE); never raises
    k = next((k for k in ("occurred_at", "valid_from") if d.get(k)), None)
    return stamp(d, k) if k else source_time_text(d)


def meta(*parts):  # short metadata shown in braces next to a line
    return ", ".join(p for p in parts if p)


def parse_recall(r):  # ref = the belief/note ref object exactly as returned
    items = [{"text": i["text"], "time": when(i), "ref": i["ref"], "kind": "fact", "rk": i.get("record_kind") or "",
              "meta": meta(i.get("record_kind"), i.get("attribution"), (i.get("home_context_ids") or [""])[0][:12])}
             for i in r["items"]]
    return items, r["coverage"]["truncated"], r["status"]


def parse_evidence(r):  # ref = SpanRef of each evidence item; event-level/unavailable supports have no quote
    return ([{"text": i["quote"], "time": when(i), "ref": i["span"], "kind": "quote", "who": i.get("actor"),
              "meta": meta(i.get("provider"), (i.get("workspace") or {}).get("repo"), (i.get("context_id") or "")[:12])}
             for i in r["items"] if i.get("span") and i.get("quote")], r["truncated"], None)


def src_time(d):  # occurred_at, else source_time ("~day" or "not after <date>"), else ""
    return d["occurred_at"] if d.get("occurred_at") else source_time_text(d)


def parse_page(r, anchor=None):  # source.around / source.timeline -> SourcePage; one quote item per text part
    items = []
    for m in r["items"]:
        for p in m["parts"]:
            ref = p["ref"]
            text = p["text"]
            if ref["utf8_end"] - ref["utf8_start"] < p["total_bytes"]:  # clipped: say which bytes of how many
                text = f"[bytes {ref['utf8_start']}-{ref['utf8_end']} of {p['total_bytes']}] " + text
            items.append({"text": text, "time": src_time(m), "ref": ref, "kind": "quote", "who": m["role"],
                          "meta": meta(m["conversation_id"][:12], "ancestry only" if r.get("path_status") == "ancestry_only" else ""), "_event": m["ref"]["event_id"]})
    if anchor:  # anchor message first (survives the size cap), then the neighbours marked before/after, in conversation order
        pos = next((i for i, it in enumerate(items) if it["_event"] == anchor), None)
        if pos is not None:
            for i, it in enumerate(items):
                it["meta"] = "anchor, " + it["meta"] if i == pos or it["_event"] == anchor else ("before, " if i < pos else "after, ") + it["meta"]
            items = [it for it in items if it["_event"] == anchor] + [it for it in items if it["_event"] != anchor]
    return items, r["truncated"], None


def parse_search(r):  # search --quotes: {"hits":[{"spans":[{event_id,revision,part_index,utf8_start,utf8_end,role,text}]}]}
    keys = ("event_id", "revision", "part_index", "utf8_start", "utf8_end")
    items = [{"text": sp["text"], "time": "", "ref": {k: sp[k] for k in keys}, "kind": "quote", "who": sp["role"]}
             for h in r["hits"] for sp in h["spans"]]
    return items, bool((r.get("coverage") or {}).get("truncated", False)), r.get("status")


KIND_RU = {"fact": "факт", "quote": "цитата", "node": "узел"}
NODE_RU = {"root": "корень", "project": "проект", "unassigned": "без проекта", "workspace": "workspace", "source": "источник", "day": "день"}


def pairs(d):
    return ", ".join(f"{k} {v}" for k, v in sorted((d or {}).items()))


def node_line(n, handles):  # one line per server node; the ref stays behind the handle
    r = n["ref"]
    k = r["kind"]
    h = handles.add({"ref": r, "kind": "node"})
    if k == "day":
        parts = [r["day"] if r["day"] != "unknown" else NO_DATE, "день"]
        if n.get("record_count") is not None:
            parts.append(f"записей {n['record_count']}")
    else:
        parts = [n.get("label") or r.get("cwd") or NODE_RU[k], n.get("source_kind") or NODE_RU[k]]
        mixed, unknown = n.get("mixed_sources", 0) > 0, n.get("unknown_workspace_sources", 0) > 0
        if k == "source":  # the counts are 0/1 here
            ws = n.get("workspace") or {}
            parts += [meta(n.get("provider"), n.get("origin")), n.get("assignment") and f"назначение {n['assignment']}", ws.get("cwd"),
                      "смена cwd" if ws.get("cwd_changed") or mixed else "", "workspace неизвестен" if unknown else ""]
            if n.get("record_count") is not None:
                parts.append(f"записей {n['record_count']}")
        else:
            if n.get("source_count") is not None:
                parts.append(f"источников {n['source_count']}")
            parts += [pairs(n.get("providers")), f"смешанных {n['mixed_sources']}" if mixed else "",
                      f"без workspace {n['unknown_workspace_sources']}" if unknown else ""]
    return f"[{h} узел] " + " · ".join(p for p in parts if p)


def node_page(page, handles):
    lines = [node_line(n, handles) for n in page["items"]]
    left = page["total"] - page["offset"] - len(lines)
    if page.get("truncated") and left > 0:
        lines.append(f"(ещё {left}; offset={page['offset'] + len(lines)})")
    return lines


def cap_lines(lines):
    out, size = [], 0
    for line in lines:
        if size + len(line.encode()) + 1 > RESULT_CAP - 20:
            out.append("[truncated]")
            break
        out.append(line)
        size += len(line.encode()) + 1
    return "\n".join(out)


def parse_handle(v):  # tolerate "h3", "[h3 факт]", "h3 факт"
    m = re.search(r"\bh(\d+)\b", str(v or ""))
    return f"h{m.group(1)}" if m else None


class Handles:
    def __init__(self):
        self.refs, self.meta, self._by = {}, {}, {}

    def add(self, item):
        key = json.dumps(item["ref"], sort_keys=True)
        if item["ref"] is not None and key in self._by:
            return self._by[key]
        h = f"h{len(self.refs) + 1}"
        self.refs[h], self.meta[h] = item["ref"], item
        if item["ref"] is not None:
            self._by[key] = h
        return h


def render(items, handles, truncated=False, status=None):
    lines, size = [], 0
    for it in items:
        h = handles.add(it)
        who = f"{it['who']}: " if it.get("who") else ""
        m = f"{{{it['meta']}}} " if it.get("meta") else ""
        line = f"[{h} {KIND_RU.get(it.get('kind'), 'цитата')}] ({it['time'] or NO_DATE}) {m}{who}{' '.join(it['text'].split())}"
        if size + len(line.encode()) + 1 > RESULT_CAP - 20:
            lines.append("[truncated]")
            break
        lines.append(line)
        size += len(line.encode()) + 1
    if truncated:
        lines.append("(results truncated)")
    return "\n".join(lines) if items else f"(no results: {status})" if status else "(no results)"


class RuntimeLost(RuntimeError):
    pass


class RuntimeClient:
    """One sequential read session. No restart/retry after a lost response."""
    def __init__(self, minerva, store, embedding_config=None, timeout=330, project_map=None):
        args = [minerva, "--data", store, "serve", "--stdio"]
        if embedding_config:
            args += ["--embedding-config", embedding_config]
        if project_map:
            args += ["--project-map", project_map]
        self.timeout, self.seq, self.closed = timeout, 0, False
        self.lock = threading.Lock()  # one request/response in flight
        self.lines = queue.Queue()
        self.proc = subprocess.Popen(args, stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
        self.reader = threading.Thread(target=self._read, daemon=True)
        self.reader.start()
        try:
            if self._receive() != {"ready": "minerva-read/1"}:
                raise RuntimeError("Minerva runtime did not become ready")
        except Exception:
            self.close()
            raise RuntimeError("Minerva runtime did not become ready") from None

    def _read(self):
        try:
            for line in self.proc.stdout:
                self.lines.put(line)
        finally:
            self.lines.put(None)

    def _receive(self):
        line = self.lines.get(timeout=self.timeout)
        if line is None:
            raise RuntimeError("Minerva runtime closed")
        return json.loads(line)

    def request(self, method, params):
        with self.lock:
            return self._request(method, params)

    def _request(self, method, params):
        if self.closed:
            raise RuntimeLost("Minerva runtime is closed")
        self.seq += 1
        try:
            frame = json.dumps({"id": self.seq, "method": method, "params": params}).encode() + b"\n"
            self.proc.stdin.write(frame)
            self.proc.stdin.flush()
            res = self._receive()
            if not isinstance(res, dict) or res.get("id") != self.seq or "elapsed_ms" not in res:
                raise ValueError()
            if bool("result" in res) == bool("error" in res):
                raise ValueError()
            return res.get("result"), res["elapsed_ms"]
        except Exception:
            self.close()
            raise RuntimeLost("Minerva runtime request failed; session stopped") from None

    def close(self):
        if self.closed:
            return
        self.closed = True
        try:
            self.proc.stdin.close()
        except OSError:
            pass
        try:
            self.proc.wait(timeout=2)
        except subprocess.TimeoutExpired:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=2)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait()
        self.reader.join()
        self.proc.stdout.close()


class Tools:
    def __init__(self, minerva, store, space, embedding_config=None, runtime=None, arm="all", project_map=None):
        self.arm, self.trace = arm, []  # trace: one dict per call, for log.jsonl
        self.bin, self.store, self.space, self.handles = minerva, store, space, Handles()
        self.emb = ["--embedding-config", embedding_config] if embedding_config else []
        self.runtime = runtime
        self.pm = ["--project-map", project_map] if project_map else []  # CLI node calls; stdio got it at serve start

    def _run(self, args, req=None, search_params=None):
        if self.runtime is not None:
            return self.runtime.request(".".join(args[:2]), search_params if search_params is not None else req)
        t0 = time.monotonic()
        path = None
        try:
            if req is not None:
                fd, path = tempfile.mkstemp(suffix=".json")
                with os.fdopen(fd, "w") as f:
                    json.dump(req, f)
                args = args + ["--request", path]
            p = subprocess.run([self.bin, "--data", self.store] + args, capture_output=True, timeout=300)
        except Exception:
            return None, int((time.monotonic() - t0) * 1000)
        finally:
            if path:
                os.unlink(path)
        wall = int((time.monotonic() - t0) * 1000)
        if p.returncode != 0:
            return None, wall
        try:
            d = json.loads(p.stdout)
        except ValueError:
            return p.stdout.decode(errors="replace"), wall
        if isinstance(d, dict) and "result" in d:
            return d["result"], d.get("elapsed_ms", wall)
        return d, wall

    def call(self, name, inp):
        """-> (text for model, elapsed_ms); also appends a trace record."""
        self._seen = ([], 0)  # (record kinds, undated count) of the parsed items
        self._scoped, self._scope = False, {}
        out, ms = self._call(name, inp)
        status = ("error" if out.startswith(("tool failed", "unknown handle")) or re.match(r"h\d+ is a ", out)
                  else "unexpected" if out == "unexpected tool output" else "empty" if out.startswith("(no results") else "ok")
        self.trace.append({"tool": name, "input": {k: inp[k] for k in ("query", "handle", "within") if k in inp}, "status": status,
                           "lines": out.count("\n") + 1 if status == "ok" else 0, "kinds": self._seen[0],
                           "undated": self._seen[1], "ms": ms, **({"scoped": self._scoped} if name == "search" else {})})
        return out, ms

    def _gist_range(self, ref):  # dates of a gist's quotes via one evidence call; "" if none (no store writes)
        res, ms = self._run(["memory", "evidence"], {"ref": ref, "max_items": 20, "max_bytes": 16384, "max_depth": 8})
        try:
            d = sorted(i["occurred_at"][:10] for i in res["items"] if i.get("occurred_at"))
        except (KeyError, TypeError, AttributeError):
            d = []
        return (d[0] if d[0] == d[-1] else f"{d[0]}..{d[-1]}") + " (по цитатам)" if d else "", ms

    def _handle(self, v):  # -> (handle, kind, ref) or (None, None, error text)
        h = parse_handle(v)
        if h not in self.handles.refs:
            return None, None, f"unknown handle{' ' + h if h else ''}: use a handle shown in earlier results."
        return h, self.handles.meta[h].get("kind"), self.handles.refs[h]

    def _source_tool(self, name, inp):  # search within a scope / around / timeline; None = plain global search
        """-> (text, ms)"""
        scope, rng = {}, {}
        if inp.get("within"):
            h, kind, ref = self._handle(inp["within"])
            if h is None:
                return ref, 0
            if kind == "node":
                if ref["kind"] != "source":
                    return f"{h} is a {ref['kind']} node: only a source node can be `within`; open it and pick a source.", 0
                scope = {"conversation_id": ref["source_id"]}
            else:
                scope = {"source": {"event_id": ref["event_id"], "revision": ref["revision"]}} if kind == "quote" else {"memory": ref}
        if inp.get("workspace"):
            scope["workspace_prefix"] = inp["workspace"]
        try:
            for k, key in (("since", "from"), ("until", "until")):
                if inp.get(k):
                    d = str(inp[k])
                    rng[key] = d if "T" in d else date.fromisoformat(d).isoformat() + "T00:00:00+03:00"
        except ValueError:
            return "tool failed: since/until must be YYYY-MM-DD or RFC3339", 0
        if name == "search":
            self._scoped = bool(inp.get("within") or inp.get("workspace"))
            self._scope = scope
            if (self.arm == "top" or inp.get("workspace")) and not inp.get("within"):
                return "tool failed: search needs `within` here. Start with recall, pick a handle, then search within it.", 0
            if self._scoped and self.runtime is None:
                return "tool failed: scoped search needs the stdio transport", 0
            return None  # same dense evidence.search as the global one, plus scope
        elif name == "around":
            h, kind, ref = self._handle(inp.get("handle"))
            if h is None:
                return ref, 0
            if kind == "node":
                return f"{h} is a node: around needs a quote handle; open({h}) a source or day node to get them.", 0
            if kind != "quote":
                return f"{h} is a fact: around does not apply; use evidence({h}) or search with within={h}.", 0
            where = {"span": ref} if "part_index" in ref else {"ref": {"event_id": ref["event_id"], "revision": ref["revision"]}}
            n = lambda k: max(0, min(int(inp.get(k, 3)), 25)) if str(inp.get(k, 3)).lstrip("-").isdigit() else 3
            res, ms = self._run(["source", "around"], {**where, "before": n("before"), "after": n("after"), "max_bytes": 12000})
            parse = lambda r: parse_page(r, ref["event_id"])
        else:  # timeline
            if not inp.get("within"):
                return "tool failed: timeline needs `within` (a handle)", 0
            limit = inp.get("limit")
            res, ms = self._run(["source", "timeline"], {"space_id": self.space, "scope": scope, **rng,
                                                         "limit": min(limit, 50) if isinstance(limit, int) and limit > 0 else 20,
                                                         "max_bytes": 12000})
            parse = parse_page
        if res is None:
            return f"tool failed: {name}", ms
        try:
            parsed = parse(res)
        except (KeyError, TypeError):
            return "unexpected tool output", ms
        self._seen = (["quote"], sum(1 for it in parsed[0] if not it["time"]))
        return render(*parsed[:1], self.handles, *parsed[1:]), ms

    def _node_tool(self, name, inp):  # list / open over node.list / node.open; never falls back to the root
        ref = {"kind": "root"}
        if name == "open" or inp.get("handle"):
            h, kind, r = self._handle(inp.get("handle"))
            if h is None:
                return r, 0
            if kind != "node":
                return f"{h} is a {'fact' if kind == 'fact' else 'quote'}, not a node: {name} takes a [hN узел] handle.", 0
            ref = r
        num = lambda k, d, hi: min(int(inp[k]), hi) if str(inp.get(k, "")).isdigit() else d
        req = {"space_id": self.space, "zone": "Europe/Moscow", "offset": num("offset", 0, 10**6), "limit": max(1, num("limit", 30, 50)),
               "parent" if name == "list" else "node": ref}
        if isinstance(inp.get("provider"), str) and inp["provider"]:
            req["provider"] = inp["provider"]
        res, ms = self._run(["node", name] + self.pm, req)
        if res is None:
            return f"tool failed: {name}", ms
        try:
            self._seen = (["node"], 0)
            if name == "list":
                lines = node_page(res, self.handles)
            else:
                n = res["node"]
                lines = [node_line(n, self.handles)]
                anchors = n.get("anchors") or []
                for i, a in enumerate(anchors):
                    qh = self.handles.add({"ref": {"event_id": a["event_id"], "revision": a["revision"]}, "kind": "quote"})
                    lines.append(f"  [{qh} цитата] {'первая запись' if i == 0 else 'последняя запись' if i == len(anchors) - 1 else 'запись'}")
                kids = node_page(res["children"], self.handles)
                lines += ["Дочерние узлы:"] + kids if kids else ["(нет дочерних узлов)"]
        except (KeyError, TypeError):
            return "unexpected tool output", ms
        return cap_lines(lines) if lines else "(no results)", ms

    def _call(self, name, inp):
        """Never echoes request content on failure."""
        q, h = inp.get("query"), inp.get("handle")
        if name not in [t["name"] for t in tools_for(self.arm)]:  # arm allowlist, checked before any Minerva call
            return f"tool failed: {name} is not available", 0
        if name in NODE_TOOLS:
            return self._node_tool(name, inp)
        if name in ("search", "around", "timeline"):
            r = self._source_tool(name, inp)
            if r:
                return r
        if name == "evidence":
            h, kind, ref = self._handle(h)
            if h is None:
                return ref, 0
            if kind != "fact":
                return f"{h} is a quote, not a fact: use around({h}) to read it in context, or recall/search for facts.", 0
        if name == "recall":
            res, ms = self._run(["memory", "recall"] + self.emb, {"space_id": self.space, "queries": [q],
                                                       "max_items": 16 if self.arm == "facts" else 8,
                                                       "max_tokens": 16384, "strategy": "auto-v1"})
        elif name == "evidence":
            res, ms = self._run(["memory", "evidence"], {"ref": self.handles.refs[h], "max_items": 20,
                                                         "max_bytes": 16384, "max_depth": 8})
        elif name == "search":
            res, ms = self._run(["evidence", "search", "--space", self.space, "--query", q,
                                 "--max-items", "8", "--quotes"] + self.emb,
                                search_params={"space_id": self.space, "query": q, "max_items": 8, "quotes": True,
                                               **({"scope": self._scope} if self._scoped else {})})
        else:
            return f"tool failed: {name}", 0
        if res is None:
            return f"tool failed: {name}", ms
        if isinstance(res, str):
            return res.encode()[:RESULT_CAP].decode(errors="ignore"), ms
        try:
            p = {"recall": parse_recall, "evidence": parse_evidence}.get(name)
            parsed = p(res) if p else parse_search(res)
            if name == "recall":
                if self.arm == "facts":  # no gists; the extra items requested above make up for the dropped ones
                    parsed = ([it for it in parsed[0] if it["rk"] != "note"][:8],) + parsed[1:]
                for it in parsed[0]:
                    if it["rk"] == "note" and not it["time"]:
                        it["time"], gms = self._gist_range(it["ref"])
                        ms += gms
            if not p:
                for it in parsed[0]:  # hits carry no time: take it from the opened span
                    o, oms = self._run(["evidence", "open"], it["ref"])
                    ms += oms
                    try:
                        it["time"] = when(o)
                    except (KeyError, TypeError, AttributeError):
                        pass
        except (KeyError, TypeError):
            return "unexpected tool output", ms
        self._seen = (sorted({it.get("rk") or it["kind"] for it in parsed[0]}), sum(1 for it in parsed[0] if not it["time"]))
        return render(*parsed[:1], self.handles, *parsed[1:]), ms


def usage_of(u):
    g = lambda k: getattr(u, k, 0) or 0
    return {"input": g("input_tokens"), "output": g("output_tokens"),
            "cache_read": g("cache_read_input_tokens"), "cache_write": g("cache_creation_input_tokens")}


class Spinner:
    """Live one-line status on stderr; a no-op unless stderr is a TTY."""
    FRAMES = "⠋⠙⠹⠸⠼⠴⠦⠧⠇⠏"

    def __init__(self, enabled=None):
        self.enabled = sys.stderr.isatty() if enabled is None else enabled
        self.tools, self._stop, self._t, self._t0 = [], threading.Event(), None, 0.0

    def start(self):
        if not self.enabled or self._t:
            return
        self._t0 = time.monotonic()
        self._stop.clear()
        self._t = threading.Thread(target=self._run, daemon=True)
        self._t.start()

    def _run(self):
        i = 0
        while not self._stop.is_set():
            tl = f" · {', '.join(self.tools)}" if self.tools else ""
            sys.stderr.write(f"\r\033[K{self.FRAMES[i % len(self.FRAMES)]} думает {time.monotonic() - self._t0:.1f} с{tl}")
            sys.stderr.flush()
            i += 1
            self._stop.wait(0.25)

    def stop(self):
        if self._t:
            self._stop.set()
            self._t.join()
            self._t = None
            sys.stderr.write("\r\033[K")
            sys.stderr.flush()


def progress(i, n, res):
    m = res["metrics"]
    print(f"[{i}/{n}] готово за {m['total_s']:.1f} с, ${m['cost_usd']}")


def ask_question(client, cfg, money, question, quiet=False):
    spin = Spinner(False if getattr(cfg, "workers", 1) > 1 else None)  # no spinner thread with parallel workers
    spin.start()
    try:
        return _ask(client, cfg, money, question, quiet, spin)
    finally:
        spin.stop()


_qid_lock, _last_qid = threading.Lock(), 0


def new_qid():  # millisecond time, made unique across threads
    global _last_qid
    with _qid_lock:
        _last_qid = max(int(time.time() * 1000), _last_qid + 1)
        return f"{_last_qid:x}"


def _ask(client, cfg, money, question, quiet, spin):
    arm = getattr(cfg, "arm", "all")
    tools = Tools(cfg.minerva, cfg.store, cfg.space, cfg.embedding_config, getattr(cfg, "runtime", None), arm,
                  getattr(cfg, "project_map", None))
    toolset = tools_for(arm)
    qid = new_qid()  # links tool_call records to the answer record
    today = datetime.now(ZoneInfo("Europe/Moscow")).strftime("%Y-%m-%d")
    system = system_prompt(today, arm)
    model = getattr(cfg, "model", MODEL)
    prices(model)
    messages = [{"role": "user", "content": question}]
    t0 = time.monotonic()
    tot = {"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}
    turns, ncalls, tool_ms = 0, 0, []
    while True:
        reserve = money.check(len(system) + len(json.dumps(messages, default=str)) + len(json.dumps(toolset)))
        first = last = None
        text = ""
        try:
            with client.messages.stream(model=model, max_tokens=MAX_TOKENS, system=system, tools=toolset,
                                        thinking={"type": "adaptive"}, messages=messages,
                                        cache_control={"type": "ephemeral"}) as stream:
                for ev in stream:
                    if ev.type == "text":
                        now = time.monotonic()
                        first = first if first is not None else now
                        last = now
                        text += ev.text
                        if not quiet:
                            spin.stop()
                            print(ev.text, end="", flush=True)
                msg = stream.get_final_message()
        except Exception:
            money.book({"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}, reserve, error=True, reserve=reserve)
            raise
        turns += 1
        u = usage_of(msg.usage)
        for k in tot:
            tot[k] += u[k]
        money.book(u, cost_of(u, model), reserve=reserve)
        uses = [b for b in msg.content if b.type == "tool_use"]
        if not uses or msg.stop_reason != "tool_use":
            break
        if not quiet:
            print()
        messages.append({"role": "assistant", "content": msg.content})
        results = []
        for b in uses:
            if ncalls >= cfg.max_tool_calls:
                out, ms = "tool budget exhausted; answer now with what you have", 0
            else:
                ncalls += 1
                spin.tools.append(b.name)
                out, ms = tools.call(b.name, b.input or {})
                tool_ms.append((b.name, ms))
                if getattr(cfg, "log", None):
                    append(cfg.log, {"kind": "tool_call", "ts": datetime.now(timezone.utc).isoformat(), "qid": qid,
                                     "label": getattr(cfg, "label", None), "arm": arm, **tools.trace[-1]})
            results.append({"type": "tool_result", "tool_use_id": b.id, "content": out})
        messages.append({"role": "user", "content": results})
        if turns > cfg.max_tool_calls + 3:
            raise CapStop("too many model turns")
    end = time.monotonic()
    if not quiet:
        print()
    cited = sorted({h for h in re.findall(r"\bh\d+\b", text) if h in tools.handles.refs}, key=lambda s: int(s[1:]))
    metrics = {"first_text_s": round(first - t0, 2) if first else None, "total_s": round(end - t0, 2),
               "chars_per_s": round(len(text) / (last - first), 1) if first and last and last > first else None,
               "turns": turns, "tool_calls": ncalls, "tool_ms": tool_ms, "usage": tot, "cost_usd": round(cost_of(tot, model), 4), "model": model}
    return {"answer": text, "cited": cited, "metrics": metrics, "arm": arm, "qid": qid,
            "cited_detail": {h: (tools.handles.meta[h]["time"], tools.handles.meta[h]["text"][:80]) for h in cited}}


def show(res):
    for h, (d, t) in res["cited_detail"].items():
        print(f"  [{h}] {d} {t}")
    m = res["metrics"]
    print(f"-- first text {m['first_text_s']}s, total {m['total_s']}s, {m['chars_per_s']} chars/s (final turn), "
          f"turns {m['turns']}, tool calls {m['tool_calls']} {m['tool_ms']}, usage {m['usage']}, ${m['cost_usd']}")


_append_lock = threading.Lock()


def append(path, rec):
    line = json.dumps(rec, ensure_ascii=False) + "\n"
    with _append_lock:
        Path(path).parent.mkdir(parents=True, exist_ok=True)
        with open(path, "a") as f:
            f.write(line)


def ask_record(cfg, q, res, rating, note, **extra):
    return {"kind": "ask", "ts": datetime.now(timezone.utc).isoformat(), "question": q,
            "answer": res["answer"], "handles_cited": res["cited"], "label": cfg.label,
            "store": cfg.store, "model": res["metrics"]["model"], "metrics": res["metrics"],
            "arm": res["arm"], "qid": res["qid"], "rating": rating, "note": note.strip(), **extra}


_runtime_lock = threading.Lock()


def bench_question(client, cfg, money, question, quiet=False):
    base = getattr(cfg, "base", cfg)  # the shared cfg: it owns the one runtime, per-unit copies only point to it
    try:
        with _runtime_lock:
            runtime = getattr(base, "runtime", None)
            if runtime is not None and runtime.closed:
                # A lost tool reply interrupts that question. Start a new session only
                # for the next question, before its first paid turn; never retry a call.
                try:
                    base.runtime = RuntimeClient(cfg.minerva, cfg.store, cfg.embedding_config, project_map=getattr(cfg, "project_map", None))
                except (RuntimeError, OSError):
                    raise RuntimeLost("Minerva runtime unavailable") from None
            cfg.runtime = getattr(base, "runtime", None)
        return ask_question(client, cfg, money, question, quiet=quiet)
    except RuntimeLost:
        append(cfg.log, {"kind": "tool_error", "ts": datetime.now(timezone.utc).isoformat(),
                         "question": question, "label": cfg.label, "store": cfg.store,
                         "model": getattr(cfg, "model", MODEL), "error": "minerva_runtime_lost"})
        print("Minerva runtime lost: question interrupted; continuing with the next question.")
        return None


def cmd_ask(client, cfg, money, inp=input):
    while True:
        q = inp("вопрос> ").strip()
        if not q:
            return
        try:
            res = bench_question(client, cfg, money, q)
        except CapStop as e:
            print(f"STOP: {e}")
            return
        if res is None:
            continue
        show(res)
        r = inp("оценка: 1 верно / 2 частично / 3 неверно, заметка (опционально): ").strip()
        rating, _, note = r.partition(" ")
        append(cfg.log, ask_record(cfg, q, res, rating, note))


def cmd_batch(client, cfg, money, inp=input):
    labels = {x.strip() for x in cfg.from_labels.split(",") if x.strip()}
    qs = []
    for l in Path(cfg.log).read_text().splitlines():
        if l.strip():
            r = json.loads(l)
            if r.get("kind") == "ask" and r.get("label") in labels and r["question"] not in qs:
                qs.append(r["question"])
    done = []
    for i, q in enumerate(qs, 1):
        try:
            res = bench_question(client, cfg, money, q, quiet=True)
        except CapStop as e:
            print(f"STOP: {e}")
            break
        if res is None:
            continue
        append(cfg.log, {"kind": "batch", "ts": datetime.now(timezone.utc).isoformat(), "question": q,
                         "answer": res["answer"], "handles_cited": res["cited"], "label": cfg.label,
                         "model": res["metrics"]["model"], "store": cfg.store, "metrics": res["metrics"],
                         "arm": res["arm"], "qid": res["qid"]})
        progress(i, len(qs), res)
        done.append((q, res))
    for q, res in done:
        print(f"\n=== {q}")
        print(res["answer"])
        show(res)
        r = inp("оценка: 1 верно / 2 частично / 3 неверно, заметка (опционально): ").strip()
        rating, _, note = r.partition(" ")
        append(cfg.log, ask_record(cfg, q, res, rating, note, batch=True))


def cmd_replay(client, cfg, money, inp=input):
    old = [json.loads(l) for l in Path(cfg.replay_log).read_text().splitlines() if l.strip()]
    old = [r for r in old if r.get("kind") == "ask" and r.get("label") == "A"]
    new = []
    for i, r in enumerate(old, 1):
        try:
            res = bench_question(client, cfg, money, r["question"], quiet=True)
        except CapStop as e:
            print(f"STOP: {e}")
            break
        if res is None:
            continue
        progress(i, len(old), res)
        new.append((r, res))
    rng = random.Random(cfg.seed)
    for r, res in new:
        a_first = rng.random() < 0.5
        mapping = {"1": "A", "2": cfg.label} if a_first else {"1": cfg.label, "2": "A"}
        ans = {"A": r["answer"], cfg.label: res["answer"]}
        print(f"\n=== {r['question']}")
        for k in ("1", "2"):
            print(f"--- ответ {k}:\n{ans[mapping[k]]}")
        pick = inp("что лучше: 1 / 2 / равно: ").strip()
        append(cfg.log, {"kind": "replay", "ts": datetime.now(timezone.utc).isoformat(), "question": r["question"],
                         "answer": res["answer"], "handles_cited": res["cited"], "label": cfg.label,
                         "store": cfg.store, "model": res["metrics"]["model"], "metrics": res["metrics"], "mapping": mapping, "seed": cfg.seed, "arm": res["arm"], "qid": res["qid"],
                         "preferred": mapping.get(pick, "equal"), "choice": pick})


# ---- nuggets: owner-written key points per question; Haiku judges coverage; pre-registered decision rule ----
JUDGE_SYSTEM = ("You grade an answer against required key points (nuggets). For each nugget decide whether the answer "
                "states it (paraphrase is fine; a missing, vague or contradicting statement does not count). Also count "
                "unsupported claims: specific factual claims in the answer that cite no handle like [h3] or that contradict "
                "a nugget. Reply with JSON only: {\"covered\": [true or false per nugget, in order], \"unsupported_claims\": N}.")
JUDGE_TOKENS = 4000


def parse_questions(text):
    """Questions file: '# id' line, then the question text, then '- nugget' lines. Text before the first '# ' is ignored."""
    qs, cur = [], None
    for line in text.splitlines():
        line = line.strip()
        if line.startswith("# "):
            cur = {"id": line[2:].strip(), "q": "", "nuggets": []}
            qs.append(cur)
        elif line.startswith("- ") and cur is not None:
            cur["nuggets"].append(line[2:].strip())
        elif line and cur is not None:
            cur["q"] = (cur["q"] + " " + line).strip()
    for q in qs:
        if not q["id"] or not q["q"] or not q["nuggets"]:
            sys.exit(f"questions file: '{q['id']}' needs a question text and at least one '- nugget' line")
    if len({q["id"] for q in qs}) != len(qs):
        sys.exit("questions file: duplicate ids")
    return qs


def log_rows(path, kind, label):
    if not Path(path).exists():
        return []
    rows = [json.loads(l) for l in Path(path).read_text().splitlines() if l.strip()]
    return [r for r in rows if r.get("kind") == kind and r.get("label") == label]


class Counter:
    """Completed-unit count; done() prints the progress line (if given) under the same lock."""
    def __init__(self, total):
        self.total, self.n, self.lock = total, 0, threading.Lock()

    def done(self, text=None):
        with self.lock:
            self.n += 1
            if text:
                print(f"[{self.n}/{self.total}] {text}")


def run_units(todo, work, workers):
    """work(unit) for every unit. workers=1: plain loop. More: a thread pool; the first CapStop stops
    new units, running ones finish, STOP is printed once. Any other error is re-raised after the running ones finish."""
    if workers <= 1:
        try:
            for u in todo:
                work(u)
        except CapStop as e:
            print(f"STOP: {e}")
        return
    stop, lock, errors = threading.Event(), threading.Lock(), []

    def run(u):
        if stop.is_set():
            return
        try:
            work(u)
        except CapStop as e:
            with lock:
                if not stop.is_set():
                    print(f"STOP: {e}")
                stop.set()
        except Exception as e:
            with lock:
                errors.append(e)
            stop.set()

    with ThreadPoolExecutor(workers) as ex:
        for u in todo:
            ex.submit(run, u)
    if errors:
        raise errors[0]


def cmd_nuggets_run(client, cfg, money):
    arms = [a for a in cfg.arms.split(",") if a]
    if not arms or any(a not in ARMS for a in arms):
        sys.exit(f"--arms: comma list of {', '.join(ARMS)}")
    sets = [(a, a) for a in arms] + ([(f"{cfg.aa}-aa", cfg.aa)] if cfg.aa else [])  # (arm_key, arm); A/A = extra repeat set
    if len({k for k, _ in sets}) != len(sets):
        sys.exit("--arms/--aa: duplicate arm key (each arm may be listed once; the A/A set is named '<arm>-aa')")
    qs = parse_questions(Path(cfg.questions).read_text())
    plan = {"questions": [q["id"] for q in qs], "arm_keys": [k for k, _ in sets], "reps": cfg.repeat}
    old = log_rows(cfg.log, "nug_plan", cfg.label)
    if old and {k: old[0][k] for k in plan} != plan:
        sys.exit("this label already has a run plan with different questions, arms or repeat; use a new --label")
    if not old:  # the plan is what the report treats as expected: a question that never got an answer must not vanish
        append(cfg.log, {"kind": "nug_plan", "ts": datetime.now(timezone.utc).isoformat(), "label": cfg.label, **plan})
    done = {(r["q_id"], r["arm_key"], r["rep"]) for r in log_rows(cfg.log, "nug_answer", cfg.label)}
    todo = [(i, q, key, arm, rep) for i, q in enumerate(qs) for key, arm in sets for rep in range(cfg.repeat) if (q["id"], key, rep) not in done]
    counter = Counter(len(todo))

    def work(unit):
        qi, q, key, arm, rep = unit
        ucfg = copy.copy(cfg)  # own cfg per unit (arm); the runtime stays the one shared on cfg
        ucfg.arm, ucfg.base = arm, cfg
        res = bench_question(client, ucfg, money, q["q"], quiet=True)
        if res is None:
            counter.done()
            return
        append(cfg.log, {"kind": "nug_answer", "ts": datetime.now(timezone.utc).isoformat(), "label": cfg.label,
                         "q_id": q["id"], "q_index": qi, "q": q["q"], "nuggets": q["nuggets"], "arm_key": key, "arm": arm, "rep": rep,
                         "answer": res["answer"], "handles_cited": res["cited"], "qid": res["qid"], "store": cfg.store,
                         "model": res["metrics"]["model"], "metrics": res["metrics"]})
        counter.done(f"{q['id']} {key} #{rep}: ${res['metrics']['cost_usd']}")

    run_units(todo, work, getattr(cfg, "workers", 1))


def parse_judge(text, n):  # -> (covered list, unsupported int) or None
    m = re.search(r"\{.*\}", text, re.S)
    try:
        d = json.loads(m.group(0))
        cov, uns = d["covered"], d["unsupported_claims"]
    except (AttributeError, ValueError, KeyError, TypeError):
        return None
    if not (isinstance(cov, list) and len(cov) == n and all(isinstance(c, bool) for c in cov)):
        return None
    if not (isinstance(uns, int) and not isinstance(uns, bool) and uns >= 0):
        return None
    return cov, uns


def openai_post(body):  # chat completions over plain urllib; tests replace this function
    req = urllib.request.Request("https://api.openai.com/v1/chat/completions", data=json.dumps(body).encode(),
                                 headers={"Authorization": "Bearer " + os.environ["OPENAI_API_KEY"], "Content-Type": "application/json"})
    for attempt in range(5):
        try:
            return json.load(urllib.request.urlopen(req, timeout=300))
        except urllib.error.HTTPError as e:
            if e.code not in (429, 500, 502, 503, 504) or attempt == 4:
                raise
            time.sleep(2 ** attempt)


def openai_judge(money, model, prompt, reserve):
    body = {"model": model, "messages": [{"role": "system", "content": JUDGE_SYSTEM}, {"role": "user", "content": prompt}],
            "response_format": {"type": "json_object"}, "max_completion_tokens": JUDGE_TOKENS}
    try:
        resp = openai_post(body)
    except Exception:
        money.book({"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}, reserve, error=True, reserve=reserve)
        raise
    u = {"input": resp["usage"]["prompt_tokens"], "output": resp["usage"]["completion_tokens"],  # output includes reasoning
         "cache_read": 0, "cache_write": 0}
    money.book(u, cost_of(u, model), reserve=reserve)
    choice = resp["choices"][0]
    return choice["message"]["content"] or "", choice["finish_reason"]


def judge_call(client, money, model, prompt):
    reserve = money.check(len(JUDGE_SYSTEM) + len(prompt))
    if model in OPENAI_MODELS:
        return openai_judge(money, model, prompt, reserve)
    try:
        with client.messages.stream(model=model, max_tokens=JUDGE_TOKENS, system=JUDGE_SYSTEM,
                                    messages=[{"role": "user", "content": prompt}]) as stream:
            msg = stream.get_final_message()
    except Exception:
        money.book({"input": 0, "output": 0, "cache_read": 0, "cache_write": 0}, reserve, error=True, reserve=reserve)
        raise
    u = usage_of(msg.usage)
    money.book(u, cost_of(u, model), reserve=reserve)
    return "".join(b.text for b in msg.content if b.type == "text"), msg.stop_reason


def cmd_nuggets_judge(client, cfg, money):
    done = {(r["q_id"], r["arm_key"], r["rep"]) for r in log_rows(cfg.log, "nug_judge", cfg.label)
            if r.get("ok") and r["model"] == cfg.model}  # only this judge's own judgments count
    uniq = {}
    for r in log_rows(cfg.log, "nug_answer", cfg.label):  # one unit per (question, arm key, rep); old duplicates ignored
        uniq.setdefault((r["q_id"], r["arm_key"], r["rep"]), r)
    todo = [r for k, r in uniq.items() if k not in done]
    counter = Counter(len(todo))

    def work(r):
        nug = "\n".join(f"{k}. {n}" for k, n in enumerate(r["nuggets"], 1))
        prompt = f"Question:\n{r['q']}\n\nNuggets:\n{nug}\n\nAnswer:\n{r['answer']}"
        text, stop = judge_call(client, money, cfg.model, prompt)
        parsed = parse_judge(text, len(r["nuggets"]))
        rec = {"kind": "nug_judge", "ts": datetime.now(timezone.utc).isoformat(), "label": cfg.label, "q_id": r["q_id"],
               "arm_key": r["arm_key"], "rep": r["rep"], "model": cfg.model, "ok": parsed is not None,
               "stop_reason": stop}
        if parsed:
            rec["covered"], rec["unsupported"] = parsed
        append(cfg.log, rec)
        counter.done(f"{r['q_id']} {r['arm_key']} #{r['rep']}: {'ok' if parsed else 'unparsed'}")

    run_units(todo, work, getattr(cfg, "workers", 1))


def wald(seq):
    """Pre-registered rule over per-question results (+1 win, -1 loss; ties already dropped), in question order."""
    w = l = 0
    for x in seq:
        w, l = w + (x > 0), l + (x < 0)
        if l <= 2 and w >= 5 + 2 * l:  # 5-0, 7-1, 9-2
            return "лучше", w, l
        if (l == 3 and w <= 1) or (l == 4 and 2 <= w <= 3):
            return "не лучше", w, l
    return "не решено", w, l


def pick_judge_model(log, label, given=None):
    """The judge model whose judgments a report uses: --judge-model, else the only one in the log for this label."""
    if given:
        return given
    models = sorted({r["model"] for r in log_rows(log, "nug_judge", label) if r.get("ok")})
    if len(models) > 1:
        sys.exit(f"label {label} has judgments from several judge models: {', '.join(models)}; pass --judge-model")
    return models[0] if models else None


def nugget_stats(log, label, judge_model=None):
    """-> (question ids in file order, {arm_key: {q_id: [coverage per rep]}}, {arm_key: [unsupported per answer]}, {arm_key: {(q_id, rep)} judged}, {arm_key: {(q_id, rep)} answered})"""
    ans = {}
    for r in log_rows(log, "nug_answer", label):
        ans.setdefault((r["q_id"], r["arm_key"], r["rep"]), r)
    judges = {}
    judge_model = pick_judge_model(log, label, judge_model)
    for r in log_rows(log, "nug_judge", label):  # one judgment per unit; the first ok one of the judge model counts
        k = (r["q_id"], r["arm_key"], r["rep"])
        if r.get("ok") and r["model"] == judge_model and k in ans:
            judges.setdefault(k, r)
    index = {k[0]: ans[k].get("q_index", 0) for k in judges}
    qids = sorted(index, key=lambda q: index[q])  # sorted() is stable: ties keep log order
    plan = log_rows(log, "nug_plan", label)  # file order (question, plan arm order, rep), whatever order parallel workers logged in
    rank = {k: i for i, k in enumerate(plan[0]["arm_keys"])} if plan else {}
    order = sorted(judges, key=lambda k: (index[k[0]], rank.get(k[1], len(rank)), k[1], k[2]))
    cov, uns, units = {}, {}, {}
    for (q, key, rep) in order:
        r = judges[(q, key, rep)]
        cov.setdefault(key, {}).setdefault(q, []).append(sum(r["covered"]) / len(r["covered"]))
        uns.setdefault(key, []).append(r["unsupported"])
        units.setdefault(key, set()).add((q, rep))
    asked = {}
    for q, key, rep in ans:
        asked.setdefault(key, set()).add((q, rep))
    return qids, cov, uns, units, asked


def mean(xs):
    return sum(xs) / len(xs) if xs else 0.0


def cmd_nuggets_report(cfg):
    judge_model = pick_judge_model(cfg.log, cfg.label, getattr(cfg, "judge_model", None))
    print(f"judge model: {judge_model}")
    qids, cov, uns, units, asked = nugget_stats(cfg.log, cfg.label, judge_model)
    arm_mean = {k: mean([c for v in cov[k].values() for c in v]) for k in cov}
    for k in cov:
        print(f"{k}: answers {len(uns[k])}, mean coverage {arm_mean[k]:.3f}, mean unsupported claims {mean(uns[k]):.2f}")
    aa = next((k for k in cov if k.endswith("-aa")), None)
    aa_diff = abs(arm_mean[aa[:-3]] - arm_mean[aa]) if aa and aa[:-3] in cov else None
    if aa_diff is not None:
        print(f"A/A ({aa[:-3]} vs {aa}): coverage difference {aa_diff:.3f}")
    out = {"arm_mean": arm_mean, "aa_diff": aa_diff}
    plans = log_rows(cfg.log, "nug_plan", cfg.label)
    for arm in ("all", "facts", "top"):
        if plans:
            p = plans[0]
            if arm not in p["arm_keys"] or "raw" not in p["arm_keys"]:
                continue
            expected = {(q, r) for q in p["questions"] for r in range(p["reps"])}
        else:
            if arm not in asked or "raw" not in asked:
                continue
            expected = asked[arm] | asked["raw"]
        missing = len(expected - (units.get(arm, set()) & units.get("raw", set())))
        if missing:  # no final verdict on partial data
            out[arm] = {"verdict": f"не решено (неполные данные: {missing} единиц без оценки)", "wins": [], "losses": []}
            print(f"{arm} vs raw: decision: {out[arm]['verdict']}; of {len(expected)} (question, rep) units; "
                  f"coverage means above are provisional")
            continue
        qm = lambda k: {q: mean(v) for q, v in cov[k].items()}
        a, b = qm(arm), qm("raw")
        d = [(q, a[q] - b[q]) for q in qids if q in a and q in b]
        wins, losses = [q for q, x in d if x > 1e-9], [q for q, x in d if x < -1e-9]
        sign = {q: (1 if x > 1e-9 else -1) for q, x in d if abs(x) > 1e-9}
        verdict, w, l = wald([sign[q] for q in qids if q in sign])
        diff = arm_mean[arm] - arm_mean["raw"]
        if verdict.startswith("лучше"):  # final rule: Wald AND the difference must exceed the A/A difference
            if aa_diff is not None and abs(diff) <= aa_diff:
                verdict = "не решено (в пределах шума A/A)"
            elif aa is None or units[aa] != units["raw"]:
                verdict += " (предварительно: A/A неполный)"
        if not plans:
            verdict += " (предварительно: нет плана прогона)"
        noise = "n/a" if aa_diff is None else "yes" if abs(diff) > aa_diff else "no (within A/A noise)"
        print(f"{arm} vs raw: coverage difference {diff:+.3f}; exceeds A/A: {noise}; questions {len(d)}, "
              f"wins {len(wins)}, losses {len(losses)}, ties {len(d) - len(wins) - len(losses)}; decision: {verdict} ({w}-{l})")
        print(f"  win ids: {', '.join(wins) or '-'}; loss ids: {', '.join(losses) or '-'}")
        out[arm] = {"verdict": verdict, "wins": wins, "losses": losses, "diff": diff}
    return out


def cmd_nuggets_blind(cfg, inp=input):
    """Owner rates n random answer pairs (all vs raw, repeat 0) blind; his choice is logged next to the judge's view."""
    ans = {(r["q_id"], r["arm_key"], r["rep"]): r for r in log_rows(cfg.log, "nug_answer", cfg.label)}
    done = {r["q_id"] for r in log_rows(cfg.log, "nug_blind", cfg.label)}
    qids = sorted(q for q, k, rep in ans if k == "all" and rep == 0 and (q, "raw", 0) in ans and q not in done)
    rng = random.Random(cfg.seed)
    rng.shuffle(qids)
    _, cov, _, _, _ = nugget_stats(cfg.log, cfg.label, getattr(cfg, "judge_model", None))
    agree = total = 0
    for q in qids[:cfg.n]:
        a, r = ans[(q, "all", 0)], ans[(q, "raw", 0)]
        mapping = {"1": "all", "2": "raw"} if rng.random() < 0.5 else {"1": "raw", "2": "all"}
        print(f"\n=== {a['q']}\nключи: " + "; ".join(a["nuggets"]))
        for k in ("1", "2"):
            print(f"--- ответ {k}:\n{(a if mapping[k] == 'all' else r)['answer']}")
        pick = inp("что лучше: 1 / 2 / равно: ").strip()
        preferred = mapping.get(pick, "equal")
        append(cfg.log, {"kind": "nug_blind", "ts": datetime.now(timezone.utc).isoformat(), "label": cfg.label, "q_id": q,
                         "mapping": mapping, "choice": pick, "preferred": preferred})
        if preferred != "equal" and q in cov.get("all", {}) and q in cov.get("raw", {}):
            ja, jr = cov["all"][q][0], cov["raw"][q][0]
            if ja != jr:
                total += 1
                agree += (ja > jr) == (preferred == "all")
    print(f"согласие с судьёй: {agree} из {total}")


def resolve_workdir(path):
    wd = Path(path).expanduser().resolve()
    tracked = (ROOT / "minerva").resolve()
    if wd == tracked or tracked in wd.parents:
        sys.exit(f"refusing workdir {wd}: inside {tracked} (private data must not enter the tracked tree)")
    return wd


def workers_arg(v):
    n = int(v)
    if n < 1:
        raise argparse.ArgumentTypeError("--workers must be 1 or more")
    return n


def main(argv=None):
    ap = argparse.ArgumentParser()
    ap.add_argument("--workdir", default=str(DEFAULT_WORKDIR), help="private data dir: log.jsonl, ledger.jsonl, store, embedding.json")
    sub = ap.add_subparsers(dest="cmd", required=True)
    for name in ("ask", "replay", "batch", "nuggets-run"):
        p = sub.add_parser(name)
        p.add_argument("--minerva", default=None, help="default: minerva/bin/minerva-aa27b53 if present, else 'minerva'")
        p.add_argument("--transport", choices=("cli", "stdio"), default="cli",
                       help="cli: one process per tool (compatible default); stdio: one read session for the whole command")
        p.add_argument("--store", default=None, help="default: <workdir>/store")
        p.add_argument("--space", default="owner")
        p.add_argument("--project-map", default=None, help="owner-project-map/1 file for serve --stdio and node tools; default: <workdir>/project-map.json if present")
        p.add_argument("--embedding-config", default=None, help="default: <workdir>/embedding.json if present")
        p.add_argument("--model", default="claude-haiku-5-5" if name == "nuggets-run" else MODEL, choices=CLAUDE_MODELS)
        p.add_argument("--label", default=None if name == "nuggets-run" else "B" if name == "replay" else "A")
        if name != "nuggets-run":
            p.add_argument("--arm", choices=ARMS, default="raw", help="raw (default): search/around/timeline only; facts: recall without notes; all; top: search only within handles; tree: raw + list/open over the project tree")
        p.add_argument("--max-tool-calls", type=int, default=20)
        p.add_argument("--cap-usd", type=float, default=5)
        p.add_argument("--total-cap-usd", type=float, default=30)
        p.add_argument("--ledger", default=None, help="default: <workdir>/ledger.jsonl")
        if name == "replay":
            p.add_argument("--log", dest="replay_log", default=None, help="default: <workdir>/log.jsonl")
            p.add_argument("--seed", type=int, default=0)
        if name == "batch":
            p.add_argument("--from-labels", default="A,S")
        if name == "nuggets-run":
            p.add_argument("--questions", required=True, help="questions file: '# id', question text, '- nugget' lines")
            p.add_argument("--arms", default="raw,facts,all")
            p.add_argument("--repeat", type=int, default=2)
            p.add_argument("--workers", type=workers_arg, default=1, help="parallel answers (default 1)")
            p.add_argument("--aa", default="raw", help="arm re-run as the A/A noise set ('' = none)")
    p = sub.add_parser("nuggets-judge")
    p.add_argument("--label", required=True)
    p.add_argument("--model", default="gpt-6-luna", choices=list(PRICES))
    p.add_argument("--cap-usd", type=float, default=None, help="default: 2 for gpt-6-luna, else 5")
    p.add_argument("--total-cap-usd", type=float, default=None, help="default: 5 for gpt-6-luna, else 30")
    p.add_argument("--ledger", default=None, help="default: <workdir>/ledger-openai.jsonl for gpt-6-luna, else ledger.jsonl")
    p.add_argument("--workers", type=workers_arg, default=1, help="parallel judge calls (default 1)")
    p = sub.add_parser("nuggets-report")
    p.add_argument("--label", required=True)
    p.add_argument("--judge-model", default=None, help="default: the only judge model in the label's log")
    p = sub.add_parser("nuggets-blind")
    p.add_argument("--label", required=True)
    p.add_argument("--judge-model", default=None, help="default: the only judge model in the label's log")
    p.add_argument("--n", type=int, default=10)
    p.add_argument("--seed", type=int, default=0)
    cfg = ap.parse_args(argv)
    wd = resolve_workdir(cfg.workdir)
    cfg.workdir = str(wd)
    cfg.log = str(wd / "log.jsonl")
    if cfg.cmd == "nuggets-report":
        return cmd_nuggets_report(cfg)
    if cfg.cmd == "nuggets-blind":
        return cmd_nuggets_blind(cfg)
    if cfg.cmd == "nuggets-run" and not cfg.label:
        ap.error("--label is required")
    openai = cfg.cmd == "nuggets-judge" and cfg.model in OPENAI_MODELS
    if cfg.cmd == "nuggets-judge":
        if cfg.cap_usd is None:
            cfg.cap_usd = 2 if openai else 5
        if cfg.total_cap_usd is None:
            cfg.total_cap_usd = 5 if openai else 30
    cfg.ledger = cfg.ledger or str(wd / ("ledger-openai.jsonl" if openai else "ledger.jsonl"))
    if cfg.cmd != "nuggets-judge":
        cfg.store = cfg.store or str(wd / "store")
        if cfg.embedding_config is None and (wd / "embedding.json").exists():
            cfg.embedding_config = str(wd / "embedding.json")
        if cfg.project_map is None and (wd / "project-map.json").exists():
            cfg.project_map = str(wd / "project-map.json")
        cfg.minerva = cfg.minerva or (str(DEFAULT_MINERVA) if DEFAULT_MINERVA.exists() else "minerva")
    if cfg.cmd == "replay" and cfg.replay_log is None:
        cfg.replay_log = str(wd / "log.jsonl")
    key_name = "OPENAI_API_KEY" if openai else "MINERVA_ANTHROPIC_API_KEY"
    if key_name not in os.environ:
        sys.exit(f"{key_name} is not set in this shell")
    client = None  # the OpenAI judge calls urllib directly
    if not openai:
        import anthropic
        client = anthropic.Anthropic(api_key=os.environ["MINERVA_ANTHROPIC_API_KEY"],
                                     max_retries=5 if cfg.cmd.startswith("nuggets") else 2)  # parallel workers meet 429/529 more often
    money = Money(cfg.ledger, cfg.cap_usd, cfg.total_cap_usd, cfg.model,
                  {"nuggets-run": "nuggets-answer", "nuggets-judge": "nuggets-judge"}.get(cfg.cmd))
    cfg.runtime = None
    try:
        if cfg.cmd == "nuggets-judge":
            return cmd_nuggets_judge(client, cfg, money)
        if cfg.transport == "stdio":
            # Verify store/runtime readiness before the first paid model turn.
            cfg.runtime = RuntimeClient(cfg.minerva, cfg.store, cfg.embedding_config, project_map=getattr(cfg, "project_map", None))
        {"ask": cmd_ask, "replay": cmd_replay, "batch": cmd_batch, "nuggets-run": cmd_nuggets_run}[cfg.cmd](client, cfg, money)
    finally:
        if cfg.runtime is not None:
            cfg.runtime.close()


if __name__ == "__main__":
    main()
