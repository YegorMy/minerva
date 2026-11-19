"""Disk preflight and per-file APFS counters for the macOS first-pass runbook."""

import ctypes
import json
import os
import shutil
import sqlite3
import struct
import subprocess
import sys
import time
from pathlib import Path

GIB = 1 << 30


def plan(db):
    with sqlite3.connect(db.resolve().as_uri() + "?mode=ro", uri=True) as conn:
        # utf8-window@1 uses 1024 bytes and overlaps by 128. UTF-8 end alignment
        # can shorten the advance by 3 bytes. Include even whitespace-only chunks.
        (chunks,) = conn.execute("""
            SELECT coalesce(sum((length(CAST(p.value ->> '$.text' AS BLOB)) + 892) / 893), 0)
            FROM conversations c JOIN events e ON e.conversation_id=c.id
            JOIN event_revisions r ON r.event_id=e.id AND r.revision=e.current_revision,
                 json_each(r.body,'$.parts') p
            WHERE c.space_id='owner' AND c.deleted=0 AND e.deleted=0
              AND p.value ->> '$.kind' IN ('text','tool_result','audio_transcription')
        """).fetchone()
        (reusable,) = conn.execute(
            "SELECT freelist_count*page_size FROM pragma_freelist_count,pragma_page_size"
        ).fetchone()
    # Prior v13 used about 7.2 kB per chunk for both generations together.
    # Reserve 16 KiB per chunk gross, plus 1 GiB for WAL/temporary work.
    # Shared APFS extents may allocate on writes even into SQLite's freelist.
    estimate = chunks * (16 << 10) + GIB
    free = shutil.disk_usage(db.parent).free
    # Leave 10 GiB for concurrent writers sharing the guard's volume.
    required = estimate + (10 + 25) * GIB
    report = {
        "chunks_upper": chunks,
        "estimated_bytes": estimate,
        "sqlite_freelist_bytes": reusable,
        "wal_temp_allowance_bytes": GIB,
        "external_margin_bytes": 10 * GIB,
        "free_bytes": free,
        "required_free_bytes": required,
    }
    print(json.dumps(report))
    return 0 if free >= required else 1


def apfs_private(path):
    # attrlist {bitmapcount, reserved, common, vol, dir, file, fork}; request
    # RETURNED_ATTRS and CMNEXT_PRIVATESIZE with FSOPT_ATTR_CMN_EXTENDED.
    attr = struct.pack("=HH5I", 5, 0, 0x80000000, 0, 0, 0, 8)
    buf = ctypes.create_string_buffer(64)
    if GETATTR(os.fsencode(path), attr, buf, len(buf), 0x20) == 0:
        length, _, _, _, _, fork = struct.unpack_from("=6I", buf.raw)
        if length >= 32 and fork & 8:
            return struct.unpack_from("=q", buf.raw, 24)[0]
    return None


def disk_kib(path):
    if not path.exists():
        return 0
    proc = subprocess.run(["/usr/bin/du", "-sk", path], capture_output=True, check=False)
    return int(proc.stdout.split()[0]) if proc.returncode == 0 else "unknown"


def watch(db, guard):
    wal = db.with_name(db.name + "-wal")
    orb = Path.home() / "Library/Group Containers/HUAQ24HBR6.dev.orbstack/data/data.img.raw"
    next_sizes = 0
    while True:
        row = {"unix_time": int(time.time()), "free_bytes": shutil.disk_usage(db.parent.parent).free}
        for tag, path in [("db", db), ("wal", wal)]:
            try:
                stat = path.stat()
            except FileNotFoundError:
                continue
            row[tag + "_bytes"] = stat.st_size
            row[tag + "_allocated"] = 512 * stat.st_blocks
            row[tag + "_private"] = apfs_private(path)
        print(json.dumps(row), flush=True)
        if time.monotonic() >= next_sizes:
            stamp = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())
            store, backup, image = (disk_kib(p) for p in (db.parent, guard.parent / "backup-v13", orb))
            with guard.open("a") as out:
                print(stamp, f"store_kib={store} backup_kib={backup} orbstack_kib={image}", file=out)
            next_sizes = time.monotonic() + 60
        time.sleep(10)


if __name__ == "__main__":
    action, path = sys.argv[1:3]
    if action == "watch":
        GETATTR = ctypes.CDLL(None).getattrlist
        watch(Path(path), Path(sys.argv[3]))
    elif action == "plan":
        sys.exit(plan(Path(path)))
    else:
        sys.exit(2)
