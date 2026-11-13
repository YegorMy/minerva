#!/usr/bin/env python3
"""Read-only Batch driver preflight: metadata only, no CLI/API calls or writes."""
import argparse
from decimal import Decimal
import json
from pathlib import Path
import sqlite3
import subprocess


def preflight(root, provider, ready, pilot, probe):
    with sqlite3.connect((root / "store-big/minerva.db").as_uri() + "?mode=ro", uri=True) as db:
        db.execute("BEGIN")
        row = db.execute("SELECT max_metered_pico FROM extraction_ledgers WHERE ledger_id='big-p2-night'").fetchone()
        if not row or row[0] != 40_000_000_000_000:
            raise ValueError("this driver requires the current reviewed $40 ledger")
        spent, opened, unknown = db.execute("""SELECT coalesce(sum(d_metered_pico),0),
            coalesce(sum(d_open_pico),0),coalesce(sum(d_unknown_pico),0)
            FROM extraction_ledger WHERE ledger_id='big-p2-night'""").fetchone()
    if min(spent, opened, unknown) < 0 or spent + opened + unknown > row[0]:
        raise ValueError("native ledger exposure is outside its cap")
    def usd(value):
        return str(Decimal(value) / Decimal(10**12))
    pending = []
    for state_file in sorted((root / "shards").glob(provider + "-[0-9][0-9][0-9]/STATE.json")):
        state = json.loads(state_file.read_text())
        if not (state.get("Remote") or {}).get("id"):
            raise ValueError("existing shard needs explicit submit reconciliation: " + state_file.parent.name)
        if not state.get("Collected"):
            pending.append(state_file.parent.name)
    plan_path = root / "shards" / pilot / "PLAN.json"
    plan = json.loads(plan_path.read_text())
    approved = None
    if probe:
        gate = subprocess.run(["python3", str(root / "approved-probe-gate.py"),
                               probe, str(plan_path)], capture_output=True, text=True)
        if gate.returncode:
            raise ValueError("approved probe does not match the frozen pilot")
        approved = json.loads((Path(probe) / "SUMMARY.json").read_text())
    return {
        "dry_run": True, "native_cap_usd": "40", "spent_usd": usd(spent),
        "open_reserve_usd": usd(opened), "unknown_reserve_usd": usd(unknown),
        "available_usd": usd(row[0] - spent - opened - unknown),
        "provider": provider, "ready": (root / ready).exists(),
        "plan_ready": (root / "plans" / provider / "extract-config.json").exists(),
        "job_id": plan["JobID"], "pending_shards": pending,
        "approved_probe": probe or None,
        "technical_accepted": approved.get("technical_accepted") if approved else None,
        "technical_rejected": approved.get("technical_rejected") if approved else None,
        "judge_valid_windows": approved.get("judge_valid_windows") if approved else None,
        "judge_incomplete": approved.get("judge_incomplete") if approved else None,
        "semantic_gate_pass": approved.get("semantic_gate_pass") if approved else None,
        "operator_approval_required": True,
    }


if __name__ == "__main__":
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("root", type=Path)
    p.add_argument("provider")
    p.add_argument("ready")
    p.add_argument("pilot")
    p.add_argument("probe", nargs="?", default="")
    args = p.parse_args()
    print(json.dumps(preflight(args.root.resolve(), args.provider, args.ready, args.pilot, args.probe)))
