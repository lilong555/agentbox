"""Host-side checks for evaluation integrity. No Docker, model, or network."""

import json
from pathlib import Path
import tempfile
import unittest

from coding_flow import candidate, grade, manifest


class GradeTests(unittest.TestCase):
    def test_reject_incomplete_reports(self):
        passing = {
            "output": 'AGENTBOX_RESULT [["test","passed"]]\n',
            "exit_code": 0,
            "reason": "exited",
            "run_id": "1",
        }
        self.assertEqual(grade(["test"], passing)["passed"], 1)
        for change in (
            {"output": ""},
            {"reason": "timeout"},
            {"exit_code": 1},
            {"output": passing["output"] * 2},
        ):
            with self.assertRaises(ValueError):
                grade(["test"], passing | change)
        for records in (
            [],
            [["test", "skipped"]],
            [["test", "failed"]],
            [["other", "passed"]],
            [["test", "passed"]] * 2,
        ):
            with self.assertRaises(ValueError):
                grade(["test"], passing | {"output": "AGENTBOX_RESULT " + json.dumps(records)})

    def test_reject_extra_changes_and_stale_checkout(self):
        with tempfile.TemporaryDirectory() as tmp:
            work = Path(tmp)
            base, dest = work / "base", work / "dest"
            for directory in (base, dest):
                directory.mkdir()
                (directory / "src.py").write_text("hello")
                (directory / "test.py").write_text("checks")
            grants = manifest(base, lambda p: p == "src.py")
            good = {"path": "src.py", "base_sha256": grants[0]["sha256"], "text": "bye"}
            for bad in (
                good | {"path": "../outside"},
                good | {"base_sha256": "stale"},
                {"path": "test.py", "base_sha256": grants[1]["sha256"], "text": "skip"},
            ):
                with self.assertRaises(ValueError):
                    candidate(base, dest, {"files": [bad]}, grants)
            self.assertFalse((work / "outside").exists())
            self.assertEqual((dest / "test.py").read_text(), "checks")
            patch = candidate(base, dest, {"files": [good]}, grants)
            self.assertEqual(patch.count(r"\ No newline at end of file"), 2)
            self.assertEqual((base / "src.py").read_text(), "hello")
            with self.assertRaises(ValueError):
                candidate(base, dest, {"files": [good]}, grants)


if __name__ == "__main__":
    unittest.main()
