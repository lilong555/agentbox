"""Host-side checks for evaluation integrity. No Docker, model, or network."""

import json
import tempfile
import unittest
from contextlib import asynccontextmanager
from pathlib import Path
from unittest.mock import AsyncMock, patch

from coding_flow import candidate, grade, manifest
from review import build_patch, digest, recording, review, unified


class GradeTests(unittest.TestCase):
    def test_patch_with_spaces(self):
        data = unified("src/价格 key.py", "old\n", "new")
        self.assertTrue(data.startswith("--- a/src/价格 key.py\t\n+++ b/src/价格 key.py\t\n"))
        self.assertIn("-old\n+new\n\\ No newline at end of file", data)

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


class ReviewTests(unittest.IsolatedAsyncioTestCase):
    def setUp(self):
        self.src = {"path": "src.py", "text": "one\n", "base_sha256": digest("one\n")}
        self.dst = self.src | {"text": "two\n"}
        self.edits = [{"path": "src.py", "revision": 1, "old": "one", "new": "two"}]

    def test_recording(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "review.json"
            doc = {"edits": self.edits}
            path.write_text(json.dumps(doc))
            self.assertEqual(recording(path, "m"), (self.edits, None))
            doc.update(patch_sha256=digest("patch"), manifest_sha256="m")
            path.write_text(json.dumps(doc))
            self.assertEqual(recording(path, "m"), (self.edits, digest("patch")))
            with self.assertRaisesRegex(ValueError, "manifest"):
                recording(path, "new")
            path.write_text(json.dumps(doc | {"patch_sha256": None}))
            with self.assertRaisesRegex(ValueError, "digest"):
                recording(path, "m")

    def test_reject_unpaired_or_unexpected_files(self):
        for before, after in (
            ([self.src], []),
            ([], [self.dst]),
            ([self.src], [self.src]),
            ([self.src, self.src], [self.dst]),
            ([self.src], [self.dst, self.dst]),
            ([self.src | {"text": "stale"}], [self.dst]),
            ([self.src], [self.dst | {"base_sha256": "wrong"}]),
            ([self.src | {"path": "other.py"}], [self.dst | {"path": "other.py"}]),
        ):
            with self.assertRaises(ValueError):
                build_patch({"files": before}, {"files": after}, {"src.py"})

    async def test_pin_diff_before_running_command(self):
        @asynccontextmanager
        async def connection(*_):
            yield object()

        expected = unified("src.py", self.src["text"], self.dst["text"])
        responses = [{}, {"files": [self.dst]}, {"files": [self.src]}, {"exit_code": 0}]
        for pin in [digest("other"), digest(expected)]:
            invoke = AsyncMock(side_effect=responses)
            with patch("review.connect", connection), patch("review.invoke", invoke):
                call = review("server", [], ["check"], edits=self.edits, expected_patch=pin)
                tools = ["replace_text", "changes", "changes"]
                if pin == digest(expected):
                    diff, result = await call
                    self.assertEqual(diff, expected)
                    self.assertEqual(result["patch_sha256"], pin)
                    tools.append("run_command")
                else:
                    with self.assertRaisesRegex(ValueError, "differs"):
                        await call
                self.assertEqual([a.args[1] for a in invoke.await_args_list], tools)
                self.assertEqual(invoke.await_args_list[2].kwargs, {"original": True})


if __name__ == "__main__":
    unittest.main()
