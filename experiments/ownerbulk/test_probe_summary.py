import json
from pathlib import Path
import tempfile
import unittest

from probe_summary import summarize


class SummaryTest(unittest.TestCase):
    def test_partial_judge_coverage_and_overlapping_attributes_are_honest(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            for sub in ("extract", "judges/v1"):
                (root / sub).mkdir(parents=True)
            report = {"Version": "owner-probe-report/1", "Scheduled": 10,
                      "States": {"accepted": 10}, "Windows": [{} for _ in range(10)]}
            extract = dict(report, Phase="extract", AcceptedFacts=91, RejectedFacts=6)
            judge = dict(report, Phase="judge", JudgeCounts={
                "valid_windows": 6, "invalid_judge": 4, "supported": 59, "time_error": 1})
            (root / "extract/REPORT.json").write_text(json.dumps(extract))
            (root / "judges/v1/REPORT.json").write_text(json.dumps(judge))
            (root / "extract/PROFILE.json").write_text('{"kind":"synthetic"}')
            summary, profile = summarize(root, "judges/v1")
            self.assertEqual(summary["judged_facts"], 59)
            self.assertEqual(summary["supported_fraction"], 1)
            self.assertTrue(summary["judge_incomplete"])
            self.assertFalse(summary["semantic_gate_pass"])
            self.assertEqual(summary["approval"], "operator-required")
            self.assertEqual(profile["profile"]["kind"], "synthetic")


if __name__ == "__main__":
    unittest.main()
