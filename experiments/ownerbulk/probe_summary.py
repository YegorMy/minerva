#!/usr/bin/env python3
"""Build metadata for an explicitly reviewed sync probe; never approve a run."""
import argparse
from collections import Counter
import json
import os
from pathlib import Path


def summarize(workspace, judge_dir):
    extract = json.loads((workspace / "extract/REPORT.json").read_text())
    judge = json.loads((workspace / judge_dir / "REPORT.json").read_text())
    profile = json.loads((workspace / "extract/PROFILE.json").read_text())
    for report, phase in ((extract, "extract"), (judge, "judge")):
        if (report["Version"] != "owner-probe-report/1" or report["Phase"] != phase
                or report["Scheduled"] != 10 or len(report["Windows"]) != 10):
            raise ValueError("expected the native ten-window probe report")
    counts = judge["JudgeCounts"]
    total = sum(counts.get(k, 0) for k in ("supported", "unsupported", "contradicted", "unclear"))
    ratio = counts.get("supported", 0) / total if total else None
    valid = counts.get("valid_windows", 0)
    # Time/role/usefulness are overlapping attributes, never extra verdicts.
    errors = Counter()
    for window in judge["Windows"]:
        if window.get("JudgeError"):
            code = window["JudgeError"]
            errors[code if code in {
                "judge evidence did not resolve", "judge payload invalid",
                "judge omitted or duplicated extracted facts",
                "judge unknown or duplicate fact ID",
            } else "other_validation_error"] += 1
    summary = {
        "version": "owner-probe-summary/1", "windows": 10, "canonical_apply": False,
        "technical_accepted": extract["AcceptedFacts"],
        "technical_rejected": extract["RejectedFacts"],
        "extraction_states": extract["States"], "judge_states": judge["States"],
        "judge_dir": judge_dir, "judge_counts": counts, "judge_errors": dict(errors),
        "judge_valid_windows": valid, "judge_incomplete": valid < 10,
        "judged_facts": total, "supported_fraction": ratio,
        "semantic_gate_pass": (valid >= 9 and ratio is not None and ratio >= .90
                               and counts.get("unsupported", 0) == 0
                               and counts.get("contradicted", 0) == 0),
        "approval": "operator-required",
    }
    return summary, {"profile": profile}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("workspace", type=Path)
    parser.add_argument("--judge-dir", default="judges/v1")
    args = parser.parse_args()
    summary, profile = summarize(args.workspace, args.judge_dir)
    os.umask(0o077)
    for name, value in (("SUMMARY.json", summary), ("profile.json", profile)):
        (args.workspace / name).write_text(json.dumps(value, indent=2) + "\n")
        (args.workspace / name).chmod(0o600)
    print(json.dumps(summary))


if __name__ == "__main__":
    main()
