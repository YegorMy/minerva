#!/usr/bin/env python3
"""Bootstrap the owner's three evidence copies on macOS, with a resumable local rehearsal."""

import argparse
import contextlib
import fcntl
import hashlib
import http.server
import json
import math
import os
import shlex
import shutil
import signal
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
from pathlib import Path

GIB = 1 << 30
KINDS = ("vector", "lexical")
STATES = {"ready", "retired", "spare"}


def write(path, obj):
    tmp = path.with_suffix(path.suffix + ".tmp")
    tmp.write_text(json.dumps(obj, indent=2) + "\n")
    tmp.replace(path)


def load(path):
    return json.loads(path.read_text())


def capture(args, **kwargs):
    return subprocess.check_output(args, text=True, **kwargs).strip()


@contextlib.contextmanager
def read_db(data):
    uri = (data / "minerva.db").as_uri() + "?mode=ro"
    if not (data / "minerva.db-wal").exists():
        uri += "&immutable=1"
    with contextlib.closing(sqlite3.connect(uri, uri=True, timeout=5)) as db:
        yield db


def snapshot(data):
    with read_db(data) as db:
        return {
            "schema": db.execute("PRAGMA user_version").fetchone()[0],
            "epochs": dict(
                db.execute("SELECT name,value FROM watermarks WHERE name IN ('corpus','control')")
            ),
            "generations": [
                r[0]
                for r in db.execute(
                    "SELECT id FROM generations WHERE space_id='owner' AND kind IN ('vector','lexical')"
                )
            ],
            "backup_bytes": db.execute("""SELECT (page_count-freelist_count)*page_size+
                        (SELECT coalesce(sum(size),0) FROM artifacts WHERE deleted=0)
                        FROM pragma_page_count,pragma_freelist_count,pragma_page_size""").fetchone()[0],
        }


def copies(data, kind, receipt):
    g = receipt["generation"]
    with read_db(data) as db:
        rows = db.execute(
            """SELECT g.state,g.id,c.slot FROM generations g
            JOIN evidence_copies c ON c.generation_id=g.id
            WHERE g.space_id='owner' AND g.kind=? AND g.state IN ('ready','retired','spare')
            AND g.manifest_sha256=? AND g.projection_profile_id=? AND g.embedding_profile_id=?
            AND g.embedding_input_policy=? AND c.applied=c.target
            AND c.applied=(SELECT coalesce(max(seq),0) FROM evidence_changes WHERE space_id='owner')
            AND g.corpus_wm=(SELECT value FROM watermarks WHERE name='corpus')
            AND g.control_wm=(SELECT value FROM watermarks WHERE name='control')""",
            (
                kind,
                g["manifest_sha256"],
                g["projection_profile_id"],
                g.get("embedding_profile_id", ""),
                g.get("embedding_input_policy", ""),
            ),
        ).fetchall()
    return rows


def clone(src, dest):
    if dest.exists():
        return
    partial = dest.with_suffix(".partial")
    if partial.exists():
        shutil.rmtree(partial)
    with (src / ".lock").open("rb") as lock:
        fcntl.flock(lock, fcntl.LOCK_SH | fcntl.LOCK_NB)
        if any(p.exists() and p.stat().st_size for p in (src / "minerva.db-wal", src / "minerva.db-journal")):
            raise RuntimeError("source needs a clean checkpoint before the APFS rehearsal")
        subprocess.run(["/bin/cp", "-cR", src, partial], check=True)
        partial.rename(dest)


class Fixture(http.server.BaseHTTPRequestHandler):
    """Local deterministic fixture. Request bodies never enter a log."""

    def log_message(self, *args):
        pass

    def do_POST(self):
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        data = []
        for i, text in enumerate(request["input"]):
            values = [x - 128 for x in hashlib.sha256(text.encode()).digest()]
            norm = math.sqrt(sum(x * x for x in values)) or 1
            data.append({"index": i, "embedding": [x / norm for x in values] + [0] * 992})
        body = json.dumps(
            {"model": request["model"], "data": data, "usage": {"prompt_tokens": len(data)}}
        ).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


def telemetry(data, run, stop):
    with (run / "disk.jsonl").open("a", buffering=1) as out:
        while not stop.is_set():
            row = {"time": time.time(), "free": shutil.disk_usage(run).free}
            for key, name in (("db", "minerva.db"), ("wal", "minerva.db-wal")):
                try:
                    stat = (data / name).stat()
                    row[key], row[key + "_allocated"] = stat.st_size, stat.st_blocks * 512
                except FileNotFoundError:
                    pass
            print(json.dumps(row), file=out)
            stop.wait(1)


def build_at(project, revision, run, binaries):
    # Build from the recorded commit even if trunk advances before --resume.
    with tempfile.TemporaryDirectory(dir=run) as temp:
        archive = Path(temp) / "src.tar"
        subprocess.run(["git", "-C", project, "archive", "-o", archive, revision, "minerva"], check=True)
        subprocess.run(["/usr/bin/tar", "-xf", archive, "-C", temp], check=True)
        for package, output in binaries:
            staged = run / (output + ".tmp")
            subprocess.run(
                ["go", "build", "-p", "4", "-o", staged, package],
                cwd=Path(temp) / "minerva",
                env={**os.environ, "CGO_ENABLED": "0"},
                check=True,
            )
            staged.replace(run / output)


def prepare_binaries(job, run, schema):
    project = Path(job["project"])
    if not all((run / name).exists() for name in ("minerva", "evidence-copy")):
        build_at(
            project,
            job["revision"],
            run,
            [("./cmd/minerva", "minerva"), ("./ops/evidence-copy", "evidence-copy")],
        )
    if not job["backup"] or (run / "backup-minerva").exists():
        return
    if schema == 20:
        os.link(run / "minerva", run / "backup-minerva")
        return
    revision = {18: "343496b", 19: "4b74cda"}[schema]
    cached = project / "minerva" / "bin" / ("minerva-" + revision)
    if cached.exists() and "vcs.revision=" + revision in capture(["go", "version", "-m", cached]):
        shutil.copy2(cached, run / "backup-minerva.tmp")
        (run / "backup-minerva.tmp").replace(run / "backup-minerva")
    else:
        build_at(project, revision, run, [("./cmd/minerva", "backup-minerva")])


def pipeline(run):
    job = load(run / "job.json")
    live = job["mode"] == "live"
    src = Path(job["source"])
    data = src if live else run / "clone.noindex"
    backup = run / "backup"
    new, helper = run / "minerva", run / "evidence-copy"
    child = None

    def terminate(*_):
        if child and child.poll() is None:
            os.killpg(child.pid, signal.SIGTERM)
            try:
                child.wait(12)
            except subprocess.TimeoutExpired:
                os.killpg(child.pid, signal.SIGKILL)
                child.wait()
        raise SystemExit(143)

    for sig in (signal.SIGTERM, signal.SIGHUP, signal.SIGINT):
        signal.signal(sig, terminate)

    def step(name, args, receipt=False):
        nonlocal child
        print(time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), name, flush=True)
        start = time.monotonic()
        suffix = ".json" if receipt else ".out"
        base = name
        attempt = 1
        while (run / (name + suffix)).exists():
            attempt += 1
            name = f"{base}-{attempt}"
        with (run / (name + ".out.tmp")).open("w") as out:
            child = subprocess.Popen(args, stdout=out, start_new_session=True)
            rc = child.wait()
        child = None
        with (run / "steps.tsv").open("a") as f:
            print(name, round(time.monotonic() - start, 3), rc, sep="\t", file=f)
        if rc:
            raise RuntimeError(f"{name} failed ({rc})")
        path = run / (name + suffix)
        (run / (name + ".out.tmp")).replace(path)
        return load(path) if receipt else None

    if not live:
        clone(src, data)
    start_file = run / "start.json"
    if not start_file.exists():
        start = snapshot(data)
        if start["schema"] not in (18, 19, 20):
            raise RuntimeError(f"expected starting schema 18, 19 or 20, got {start['schema']}")
        write(start_file, start)
    start = load(start_file)
    current = snapshot(data)
    if current["epochs"] != start["epochs"]:
        raise RuntimeError(
            "source watermarks changed since this run; start a new bootstrap for the new corpus"
        )
    stop = threading.Event()
    observer = threading.Thread(target=telemetry, args=(data, run, stop), daemon=True)
    observer.start()
    server = None
    try:
        prepare_binaries(job, run, start["schema"])
        if job["backup"]:
            if not backup.exists():
                if current["schema"] != start["schema"]:
                    raise RuntimeError("original backup is missing after migration")
                for partial in run.glob(".alune-backup-*"):
                    shutil.rmtree(partial)
                floor = int(os.environ.get("GUARD_DISK_GB", "25")) * GIB
                need = start["backup_bytes"] + floor + 12 * GIB
                if shutil.disk_usage(run).free < need:
                    raise RuntimeError(
                        f"backup and build need {need} free bytes including the guard floor; choose --no-backup only for a new run"
                    )
                step("backup", [run / "backup-minerva", "--data", data, "backup", "--to", backup])
            if not (backup / "manifest.json").is_file() or snapshot(backup)["schema"] != start["schema"]:
                raise RuntimeError("incomplete pre-migration backup")
        config = load(run / "profile.json")
        if live:
            if (config["provider"], config["base_url"], config["model"]) != (
                "openai-compatible",
                "http://127.0.0.1:3999/v1",
                "bge-m3-mlx-fp16",
            ):
                raise RuntimeError("unexpected live oMLX endpoint or model")
            import urllib.request

            with urllib.request.urlopen(config["base_url"] + "/models", timeout=10) as r:
                if not any(m["id"] == config["model"] for m in json.load(r)["data"]):
                    raise RuntimeError("configured oMLX model unavailable")
        else:
            server = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Fixture)
            threading.Thread(target=server.serve_forever, daemon=True).start()
            config.update(
                base_url=f"http://127.0.0.1:{server.server_port}/v1",
                model="bootstrap-synthetic",
                model_revision="sha256-padded-v1",
                api_key_env="",
            )
        config_path = run / "embedding.json"
        write(config_path, config)
        step(
            "migrate",
            [
                new,
                "--data",
                data,
                "search",
                "--space",
                "evidence-bootstrap-probe",
                "--query",
                "bootstrap",
                "--limit",
                "1",
            ],
        )
        if snapshot(data)["schema"] != 20:
            raise RuntimeError("expected schema 020")
        # Opening the store above marks interrupted builds failed. Only discard
        # unpublished evidence created since this maintenance run began.
        with read_db(data) as db:
            failed = [
                r[0]
                for r in db.execute(
                    "SELECT id FROM generations WHERE space_id='owner' AND kind IN ('lexical','vector') AND state='failed'"
                )
            ]
        for gen in set(failed) - set(start["generations"]):
            step("prune-" + gen, [helper, "prune-failed", data, gen])
        receipts = {}
        for kind in KINDS:
            receipts[kind] = step("current-" + kind, [helper, data, config_path, kind, "current"], True)
        for kind in KINDS:
            for attempt in range(1, 4):
                rows = copies(data, kind, receipts[kind])
                if len(rows) == 3 and {r[0] for r in rows} == STATES:
                    break
                result = step(f"warm-{kind}-{attempt}", [helper, data, config_path, kind, "warm"], True)
                if (
                    result["calls"]
                    or result["generation"]["manifest_sha256"]
                    != receipts[kind]["generation"]["manifest_sha256"]
                ):
                    raise RuntimeError("warm copy changed manifest or invoked the model")
            else:
                if {r[0] for r in copies(data, kind, receipts[kind])} != STATES:
                    raise RuntimeError(f"{kind} did not converge to three copies")
        idle = step(
            "empty",
            [
                new,
                "--data",
                data,
                "evidence",
                "build",
                "--incremental",
                "--space",
                "owner",
                "--embedding-config",
                config_path,
                "--progress",
                "never",
            ],
            True,
        )
        states = {}
        for kind in KINDS:
            rows = copies(data, kind, receipts[kind])
            ready = [r[1] for r in rows if r[0] == "ready"]
            g = next(x for x in idle["generations"] if x["kind"] == kind)
            with read_db(data) as db:
                inventory = dict(
                    db.execute(
                        """SELECT state,count(*) FROM generations WHERE space_id='owner'
                      AND kind=? AND state IN ('building','ready','retired','spare') GROUP BY state""",
                        (kind,),
                    )
                )
            if (
                not g.get("documents")
                or inventory != {k: 1 for k in STATES}
                or len({r[2] for r in rows}) != 3
                or ready != [g["generation_id"]]
                or not g.get("unchanged")
                or idle["manifest"]["sha256"] != receipts[kind]["generation"]["manifest_sha256"]
            ):
                raise RuntimeError(f"invalid final topology or empty receipt for {kind}")
            if kind == "vector" and (g["usage"]["calls"] != 0 or g["vectors"] != g["documents"]):
                raise RuntimeError("empty vector pass failed")
            states[kind] = rows
        if snapshot(data)["epochs"] != start["epochs"]:
            raise RuntimeError("source watermarks changed during bootstrap")
        write(
            run / "summary.json",
            {
                "mode": job["mode"],
                "revision": job["revision"],
                "schema": 20,
                "copies": states,
                "empty": idle,
                "backup": str(backup) if job["backup"] and live else None,
                "backup_verified": job["backup"],
                "source_epochs": start["epochs"],
            },
        )
    finally:
        stop.set()
        observer.join()
        if server:
            server.shutdown()
            server.server_close()


def worker(run):
    job = load(run / "job.json")
    with (run / "worker.lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        with (run / "worker.log").open("a") as log:
            rc = 0
            if not (run / "summary.json").exists():
                rc = subprocess.call(
                    [
                        "/bin/zsh",
                        Path(job["project"]) / ".hive-workspace/big-memory/guard.sh",
                        run / "guard.log",
                        "--",
                        sys.executable,
                        run / "runbook.py",
                        "--pipeline",
                        run,
                    ],
                    stdout=log,
                    stderr=log,
                )
            if rc == 0 and job["mode"] == "rehearsal":
                for name in ("clone.noindex", "backup"):
                    if (run / name).exists():
                        shutil.rmtree(run / name)
            write(run / "exit.json", {"code": rc})
            if rc == 0:
                (run / "done").touch()
            return rc


def main():
    os.umask(0o077)
    if len(sys.argv) == 3 and sys.argv[1] in ("--worker", "--pipeline"):
        run = Path(sys.argv[2]).resolve()
        if Path(__file__).resolve() != run / "runbook.py" or not run.name.startswith("evidence-bootstrap."):
            raise ValueError("internal worker requires its own saved run directory")
        if sys.argv[1] == "--worker":
            return worker(run)
        pipeline(run)
        return 0
    parser = argparse.ArgumentParser(
        description=__doc__,
        epilog=(
            "Default rehearses backup, schema migration, index warm-up and verification on an APFS clone "
            "with a deterministic loopback fixture. --live writes the owner's store and uses local oMLX. "
            "Examples: %(prog)s | %(prog)s --live | %(prog)s --live --resume RUN. "
            "Outputs the tmux session and run directory. Inspect steps.tsv, disk.jsonl, guard.log, summary.json and exit.json."
        ),
    )
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument(
        "--live", action="store_true", help="migrate and build on the canonical store (explicit owner GO)"
    )
    mode.add_argument("--dry-run", action="store_true", help="rehearse on an APFS clone (default)")
    parser.add_argument(
        "--no-backup", action="store_true", help="skip the native pre-migration backup for this new run"
    )
    parser.add_argument(
        "--resume",
        type=Path,
        help="resume an unfinished run with its original binaries, profile and backup choice",
    )
    args = parser.parse_args()
    module = Path(__file__).resolve().parents[1]
    project = Path(
        capture(["git", "worktree", "list", "--porcelain"], cwd=module)
        .splitlines()[0]
        .removeprefix("worktree ")
    )
    bm = project / ".hive-workspace/big-memory"
    name = "live" if args.live else "rehearsal"
    if args.resume:
        run = args.resume.resolve()
        if args.no_backup or run.parent != bm or not run.name.startswith("evidence-bootstrap."):
            parser.error("--resume takes the original backup choice and an existing bootstrap run")
        if load(run / "job.json")["mode"] != name or (run / "done").exists():
            parser.error("expected an unfinished run of the selected mode (live requires --live)")
    else:
        run = Path(tempfile.mkdtemp(prefix="evidence-bootstrap.", dir=bm))
        # Keep the morning operation on schema 020 even after heap migration 021 lands.
        revision = "b674604ac5f3e3baf31c58ddf8699759c56f121d"
        write(
            run / "job.json",
            {
                "mode": name,
                "backup": not args.no_backup,
                "source": str(bm / "store-big-v13.noindex"),
                "project": str(project),
                "revision": revision,
            },
        )
        shutil.copy2(bm / "embedding-c16.json", run / "profile.json")
        shutil.copy2(__file__, run / "runbook.py")
    session = "evidence-bootstrap-" + run.suffix[1:]
    subprocess.run(
        [
            "tmux",
            "new-session",
            "-d",
            "-s",
            session,
            shlex.join([sys.executable, str(run / "runbook.py"), "--worker", str(run)]),
        ],
        check=True,
    )
    print(f"tmux={session} mode={name} run={run}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
