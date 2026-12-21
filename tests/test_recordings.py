"""Offline replay checks over the published edits and pinned Flask text."""

import json
import unittest

from flask_cases import sha
from recordings import DATA, apply_edits, last_exit, rebuild, tool_stats


class EvidenceTests(unittest.TestCase):
    def test_count_last_command_once_per_attempt(self):
        record = json.loads((DATA / "issue/report.json").read_bytes())
        trials = [t for case in record["cases"] for t in case["trials"]]
        stats = tool_stats(trials)
        self.assertEqual((stats["zero"], stats["rejected"]), (5, 5))
        self.assertEqual((stats["distinct_zero"], stats["distinct_rejected"]), (4, 4))
        trace = trials[0]["trace"]
        for altered in (
            trace[:-1],
            trace[-2:],
            [*trace[:-1], trace[-3], trace[-1]],
            [*trace[:-2], trace[-2] | {"reason": "timeout"}, trace[-1]],
        ):
            with self.assertRaisesRegex(ValueError, "completed command"):
                last_exit({"trace": altered})

    def test_reject_drift(self):
        record = json.loads((DATA / "regression/report.json").read_bytes())
        case = record["cases"][0]
        trial = case["trials"][0]
        self.assertEqual(sha(rebuild("regression", case, trial).encode()), trial["patch_sha256"])
        with self.assertRaisesRegex(ValueError, "metadata"):
            rebuild("regression", case | {"commit": "other"}, trial)
        with self.assertRaisesRegex(ValueError, "patch digest"):
            rebuild("regression", case, trial | {"patch_sha256": "other"})
        event = next(e for e in trial["trace"] if e["tool"] == "replace_text")
        event["result_sha256"] = sha(b"wrong")
        with self.assertRaisesRegex(ValueError, "trace"):
            rebuild("regression", case, trial)

    def test_reject_overlapping_match_and_stale_revision(self):
        edit = {"path": "a", "old": "aa", "new": "b", "revision": 1}
        with self.assertRaisesRegex(ValueError, "exact match"):
            apply_edits("a", "aaa", [edit], [{}])
        with self.assertRaisesRegex(ValueError, "revision"):
            apply_edits("a", "aa", [edit | {"revision": 2}], [{}])


if __name__ == "__main__":
    unittest.main()
