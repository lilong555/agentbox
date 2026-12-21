"""Offline replay checks over the published edits and pinned Flask text."""

import json
import unittest

from flask_cases import sha
from recordings import DATA, apply_edits, rebuild


class EvidenceTests(unittest.TestCase):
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
