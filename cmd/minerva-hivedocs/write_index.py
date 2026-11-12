"""Build the --write-index JSON for minerva-hivedocs.

Usage: python3 -I write_index.py OUT.json --under /abs/prefix [--under ...] SESSION_FILE_OR_DIR ...

Reads Claude Code session JSONL (assistant tool_use Write/Edit/MultiEdit/NotebookEdit with
input.file_path, record timestamp) and Codex rollout JSONL (apply_patch headers
"*** Add/Update/Delete File:" and "*** Move to:"; relative paths resolved against the session cwd).
Only .md/.yaml/.yml paths below an --under prefix are kept. Output (mode 0600) holds only
{abs_path: {"first_write": RFC3339 UTC, "last_write": RFC3339 UTC, "session": id of the first,
"write_shas": {sha256 of a Claude Write input.content: latest RFC3339 UTC of a Write with that content}}}.
first/last_write cover every event kind (Write, Edit, MultiEdit, NotebookEdit, apply_patch) and are
hints only: Edit/patch events carry no full content. write_shas lets the importer prove that the
CURRENT file bytes were written by a Write event. No message text is written. Help: -h.
"""
import hashlib
import json
import os
import re
import sys
from datetime import datetime, timezone

EXT = (".md", ".yaml", ".yml")
CLAUDE_TOOLS = {"Write", "Edit", "MultiEdit", "NotebookEdit"}
PATCH = re.compile(r'\*\*\* (?:Add|Update|Delete) File: ([^\n\\"\'`]+)|\*\*\* Move to: ([^\n\\"\'`]+)')


def parse_ts(ts):
    try:
        return datetime.fromisoformat(ts.replace("Z", "+00:00")).astimezone(timezone.utc)
    except Exception:
        return None


def session_files(args):
    for a in args:
        if os.path.isdir(a):
            for dp, _, fn in os.walk(a):
                for n in sorted(fn):
                    if n.endswith(".jsonl"):
                        yield os.path.join(dp, n)
        elif a.endswith(".jsonl"):
            yield a


def main(argv):
    if "-h" in argv or "--help" in argv or len(argv) < 2:
        print(__doc__)
        return 0 if ("-h" in argv or "--help" in argv) else 2
    out, unders, srcs, it = argv[0], [], [], iter(argv[1:])
    for a in it:
        if a == "--under":
            unders.append(os.path.normpath(next(it)))
        else:
            srcs.append(a)
    if not unders or not srcs:
        print("need at least one --under and one session path", file=sys.stderr)
        return 2
    first = {}
    last = {}
    shas = {}

    def add(path, ts, sess, content=None):
        if not isinstance(path, str) or not path.lower().endswith(EXT):
            return
        p = os.path.normpath(path)
        t = parse_ts(ts) if isinstance(ts, str) else None
        if t is None or not any(p.startswith(u + os.sep) for u in unders):
            return
        if p not in first or t < first[p][0]:
            first[p] = (t, sess)
        if p not in last or t > last[p]:
            last[p] = t
        if isinstance(content, str):
            h = hashlib.sha256(content.encode("utf-8")).hexdigest()
            d = shas.setdefault(p, {})
            if h not in d or t > d[h]:
                d[h] = t

    for f in session_files(srcs):
        sub = "/subagents/" in f
        sess = f.split("/subagents/")[0].rsplit("/", 1)[-1] if sub else os.path.basename(f)[:-6]
        sess = re.sub(r"^rollout-\d{4}-\d{2}-\d{2}T[\d-]+-", "cx:", sess)
        cwd = None
        with open(f, "rb") as fh:
            for raw in fh:
                try:
                    d = json.loads(raw)
                except Exception:
                    continue
                if not isinstance(d, dict):
                    continue
                ts = d.get("timestamp")
                pl = d.get("payload") if isinstance(d.get("payload"), dict) else {}
                if d.get("type") in ("session_meta", "turn_context"):
                    cwd = cwd or pl.get("cwd")
                    continue
                if d.get("type") == "assistant" and isinstance(d.get("message"), dict):
                    cont = d["message"].get("content")
                    for x in cont if isinstance(cont, list) else []:
                        if isinstance(x, dict) and x.get("type") == "tool_use" and x.get("name") in CLAUDE_TOOLS:
                            inp = x.get("input") or {}
                            add(inp.get("file_path") or inp.get("notebook_path"), ts, sess,
                                inp.get("content") if x.get("name") == "Write" else None)
                elif d.get("type") == "response_item":
                    text = None
                    if pl.get("type") == "custom_tool_call" and "apply_patch" in str(pl.get("input"))[:200000]:
                        text = pl.get("input")
                    elif pl.get("type") == "function_call" and pl.get("name") == "apply_patch":
                        text = pl.get("arguments")
                    for m in PATCH.finditer(text if isinstance(text, str) else ""):
                        path = (m.group(1) or m.group(2)).strip()
                        if not os.path.isabs(path):
                            if not cwd:
                                continue
                            path = os.path.join(cwd, path)
                        add(path, ts, sess)
    def z(t):
        return t.isoformat().replace("+00:00", "Z")

    res = {}
    for p, (t, s) in sorted(first.items()):
        res[p] = {"first_write": z(t), "last_write": z(last[p]), "session": s,
                  "write_shas": {h: z(w) for h, w in sorted(shas.get(p, {}).items())}}
    fd = os.open(out, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w") as fh:
        json.dump(res, fh, indent=1)
    print(len(res), "paths")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
