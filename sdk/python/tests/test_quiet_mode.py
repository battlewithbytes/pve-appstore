"""Tests for the quiet=True path on BaseApp._run / run_command / run_shell.

Added 2026-05-22 alongside the deadlock fix: when a subprocess produces
high-volume output, callers can opt into quiet mode so the SDK keeps only
the last N lines and never forwards per-line to the log writer (which
deadlocks against host-side back-pressure).
"""
from __future__ import annotations

import sys
import pytest

from appstore.base import BaseApp


class _FakeLogger:
    def __init__(self) -> None:
        self.infos: list[str] = []
        self.warns: list[str] = []

    def info(self, msg: str) -> None:
        self.infos.append(msg)

    def warn(self, msg: str) -> None:
        self.warns.append(msg)


class _FakePermissions:
    def check_command(self, _name: str) -> None:
        return


class _Harness(BaseApp):
    """Minimal BaseApp subclass that skips the real install lifecycle."""

    def __init__(self) -> None:  # noqa: D401 -- intentionally avoid super().__init__
        self.log = _FakeLogger()
        self.permissions = _FakePermissions()

    def install(self) -> None:  # pragma: no cover -- required abstract method
        pass


def _spam_cmd(n_lines: int) -> list[str]:
    """A command that prints n_lines numbered lines and exits 0."""
    return [sys.executable, "-c", f"for i in range({n_lines}): print(f'spam line {{i}}')"]


def _is_forwarded_spam(log_msg: str) -> bool:
    """A per-line forward starts with 'spam line ' followed by a digit, exactly."""
    return log_msg.startswith("spam line ") and log_msg[len("spam line "):].isdigit()


def test_quiet_true_does_not_forward_per_line() -> None:
    h = _Harness()
    result = h.run_command(_spam_cmd(500), quiet=True)
    assert result.returncode == 0
    # In quiet mode, no per-line spam should reach the log.
    forwarded = [m for m in h.log.infos if _is_forwarded_spam(m)]
    assert forwarded == [], f"unexpected per-line forwarding in quiet mode: {forwarded[:3]}"
    # The ring buffer should hold the last 200 lines in result.stdout.
    captured = result.stdout.splitlines()
    assert len(captured) == 200, f"expected 200 ring-buffered lines, got {len(captured)}"
    assert captured[-1] == "spam line 499"
    assert captured[0] == "spam line 300"


def test_quiet_false_keeps_legacy_behavior() -> None:
    h = _Harness()
    result = h.run_command(_spam_cmd(5), quiet=False)
    assert result.returncode == 0
    forwarded = [m for m in h.log.infos if _is_forwarded_spam(m)]
    assert len(forwarded) == 5


def test_quiet_failure_surfaces_tail_in_exception() -> None:
    h = _Harness()
    cmd = [sys.executable, "-c", "import sys; print('boom'); sys.exit(7)"]
    with pytest.raises(RuntimeError) as excinfo:
        h.run_command(cmd, quiet=True)
    msg = str(excinfo.value)
    assert "exit 7" in msg
    assert "boom" in msg
    assert "quiet mode" in msg


def test_run_shell_passes_quiet_through() -> None:
    h = _Harness()
    result = h.run_shell(
        f"{sys.executable} -c 'for i in range(1000): print(i)'",
        quiet=True,
    )
    assert result.returncode == 0
    # No per-line numeric forwarding -- shell stdout was ring-buffered.
    numeric_forwards = [m for m in h.log.infos if m.isdigit()]
    assert numeric_forwards == [], f"unexpected numeric forwards: {numeric_forwards[:3]}"
    assert result.stdout.splitlines()[-1] == "999"


def test_quiet_bounds_a_single_huge_line() -> None:
    app = _Harness()
    code = "import sys; sys.stdout.write('x' * 2_000_000 + '\\n' + 'last line\\n')"
    result = app._run([sys.executable, "-c", code], quiet=True)
    out = result.stdout.splitlines()
    assert out[-1] == "last line"
    assert len(out[0]) < BaseApp._QUIET_LINE_CHARS + 100
    assert out[0].endswith(f"...[{2_000_000 - BaseApp._QUIET_LINE_CHARS} more characters cut]")
    assert len(result.stdout) < BaseApp._QUIET_TAIL_LINES * (BaseApp._QUIET_LINE_CHARS + 100)


def test_quiet_keeps_exact_cap_line_and_unterminated_last_line() -> None:
    app = _Harness()
    cap = BaseApp._QUIET_LINE_CHARS
    code = f"import sys; sys.stdout.write('a' * {cap} + '\\n' + 'b' * {cap})"
    result = app._run([sys.executable, "-c", code], quiet=True)
    assert result.stdout.splitlines() == ["a" * cap, "b" * cap]
