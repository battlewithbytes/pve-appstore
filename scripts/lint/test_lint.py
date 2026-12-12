"""Tests for scripts/lint/lint.py (run with `make lint-selftest`).

They use stand-in linter executables, so they need neither staticcheck nor
ruff and never touch the real baselines.
"""
import collections
import contextlib
import io
import json
import os
import pathlib
import stat
import sys
import tempfile
import unittest
from unittest import mock

sys.path.insert(0, str(pathlib.Path(__file__).resolve().parent))
import lint  # noqa: E402


def fake_tool(directory, name, stdout, code, stderr=""):
    """Write an executable that prints a version, or stdout/stderr and exits code."""
    path = pathlib.Path(directory) / name
    path.write_text(
        "#!/usr/bin/env python3\n"
        "import sys\n"
        "if sys.argv[1:2] == ['--version']:\n"
        "    print('ruff 0.17.7'); sys.exit(0)\n"
        f"sys.stdout.write({stdout!r}); sys.stderr.write({stderr!r}); sys.exit({code})\n"
    )
    path.chmod(path.stat().st_mode | stat.S_IXUSR)
    return str(path)


def ruff_item(code, message, filename="sdk/python/appstore/x.py"):
    return {"code": code, "message": message, "filename": str(lint.ROOT / filename), "location": {"row": 1, "column": 1}}


class LintRunnerTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        # Keep the runner's own report out of the test output.
        for redirect in (contextlib.redirect_stdout, contextlib.redirect_stderr):
            cm = redirect(io.StringIO())
            cm.__enter__()
            self.addCleanup(cm.__exit__, None, None, None)
        self.dir = pathlib.Path(self.tmp.name)

    def ruff(self, items, code):
        exe = fake_tool(self.dir, "ruff", json.dumps(items), code)
        return mock.patch.dict(os.environ, {"RUFF": exe, "RUFF_VERSION": "0.17.7"})

    def test_ruff_syntax_error_is_a_tool_error(self):
        for code in ("invalid-syntax", None, "E999"):
            with self.subTest(code=code), self.ruff([ruff_item(code, "Expected an identifier")], 1):
                with self.assertRaises(lint.ToolError):
                    lint.ruff_findings()

    def test_ruff_ordinary_finding_is_counted(self):
        with self.ruff([ruff_item("F401", "`os` imported but unused", "sdk/python/a b.py")], 1):
            found = lint.ruff_findings()
        self.assertEqual(sum(found.values()), 1)
        self.assertTrue(next(iter(found)).startswith("sdk/python/a b.py\tF401\t"))

    def test_ruff_fatal_exit_and_silent_exit_1_fail(self):
        with self.ruff([], 2), self.assertRaises(lint.ToolError):
            lint.ruff_findings()
        with self.ruff([], 1), self.assertRaises(lint.ToolError):
            lint.ruff_findings()

    def test_staticcheck_stderr_and_compile_errors_fail(self):
        cases = {
            "stderr": ("", 1, "STATICCHECK_CACHE is not an absolute path"),
            "compile": (json.dumps({"code": "compile", "message": "undefined: x", "location": {"file": str(lint.ROOT / "a.go"), "line": 1}}) + "\n", 1, ""),
            "garbage": ("not json\n", 1, ""),
        }
        for name, (out, code, err) in cases.items():
            exe = fake_tool(self.dir, f"sc-{name}", out, code, err)
            with self.subTest(name), mock.patch.dict(os.environ, {"STATICCHECK": exe}):
                with self.assertRaises(lint.ToolError):
                    lint.staticcheck_findings()

    def test_gofmt_exit_status(self):
        diff = "--- a.go.orig\n+++ a.go\n@@ -1 +1 @@\n-x  := 1\n+x := 1\n"
        with mock.patch.object(lint, "tracked", lambda pattern: ["a.go"]):
            for code in (0, 1):  # older and newer gofmt report a diff differently
                exe = fake_tool(self.dir, f"gofmt{code}", diff, code)
                with self.subTest(code=code), mock.patch.dict(os.environ, {"GOFMT": exe}):
                    self.assertEqual(lint.gofmt_findings(), collections.Counter({"a.go": 2}))
            for name, (out, code, err) in {"silent-1": ("", 1, ""), "exit-2": ("", 2, "a.go:1: syntax error"), "stderr": (diff, 0, "warning")}.items():
                exe = fake_tool(self.dir, f"gofmt-{name}", out, code, err)
                with self.subTest(name), mock.patch.dict(os.environ, {"GOFMT": exe}):
                    with self.assertRaises(lint.ToolError):
                        lint.gofmt_findings()

    def test_failed_update_leaves_every_baseline_unchanged(self):
        baselines = self.dir / "baselines"
        baselines.mkdir()
        before = {n: f"existing {n}\t1\n" for n in lint.LINTERS}
        for n, text in before.items():
            (baselines / f"{n}.txt").write_text(text)

        def broken():
            raise lint.ToolError("ruff could not parse x.py")

        producers = {
            "gofmt": lambda: collections.Counter({"a.go": 3}),
            "staticcheck": lambda: collections.Counter({"k": 1}),
            "ruff": broken,
        }
        with mock.patch.object(lint, "BASELINES", baselines), mock.patch.dict(lint.PRODUCERS, producers):
            self.assertEqual(lint.main(["lint.py", "update"]), 2)
        for n, text in before.items():
            self.assertEqual((baselines / f"{n}.txt").read_text(), text, n)
        self.assertEqual(sorted(p.name for p in baselines.iterdir()), sorted(f"{n}.txt" for n in lint.LINTERS))

    def test_check_reports_new_and_accepts_baselined(self):
        baselines = self.dir / "baselines"
        baselines.mkdir()
        (baselines / "staticcheck.txt").write_text("old\n")
        with mock.patch.object(lint, "BASELINES", baselines):
            with mock.patch.dict(lint.PRODUCERS, {"staticcheck": lambda: collections.Counter({"old": 1})}):
                self.assertEqual(lint.check("staticcheck"), 0)
            with mock.patch.dict(lint.PRODUCERS, {"staticcheck": lambda: collections.Counter({"old": 1, "new": 1})}):
                self.assertEqual(lint.check("staticcheck"), 1)


if __name__ == "__main__":
    unittest.main()
