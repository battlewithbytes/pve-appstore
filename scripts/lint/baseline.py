#!/usr/bin/env python3
"""Compare linter findings with a committed baseline.

Usage:
    <linter> | scripts/lint/baseline.py check NAME
    <linter> | scripts/lint/baseline.py update NAME

Findings are read one per line from stdin. Line and column numbers are
stripped so that unrelated edits that move code do not count as new findings.
`check` fails (exit 1) only for findings that are not in
scripts/lint/baselines/NAME.txt, so existing debt does not block a change but
nothing new gets added. Findings that disappeared are reported so the baseline
can be shrunk with `update`.
"""
import collections
import pathlib
import re
import sys

BASELINES = pathlib.Path(__file__).resolve().parent / "baselines"

# path:line:col: msg  /  path:line: msg  ->  path: msg
POS = re.compile(r"^(?P<path>[^:\s]+):\d+(?::\d+)?:\s*")


def normalize(line: str) -> str:
    line = line.rstrip()
    m = POS.match(line)
    if m:
        line = f"{m.group('path')}: {line[m.end():]}"
    return line


def read_findings(stream) -> collections.Counter:
    found = collections.Counter()
    for raw in stream:
        line = normalize(raw)
        if line:
            found[line] += 1
    return found


def main(argv) -> int:
    if len(argv) != 3 or argv[1] not in ("check", "update"):
        print(__doc__, file=sys.stderr)
        return 2
    mode, name = argv[1], argv[2]
    if not re.fullmatch(r"[a-z0-9-]+", name):
        print(f"bad baseline name {name!r}", file=sys.stderr)
        return 2
    path = BASELINES / f"{name}.txt"
    current = read_findings(sys.stdin)

    if mode == "update":
        BASELINES.mkdir(parents=True, exist_ok=True)
        lines = sorted(current.elements())
        path.write_text("".join(l + "\n" for l in lines))
        print(f"{name}: baseline now has {len(lines)} finding(s)")
        return 0

    baseline = collections.Counter()
    if path.exists():
        with path.open() as f:
            baseline = read_findings(f)
    new = current - baseline
    fixed = baseline - current
    if fixed:
        print(f"{name}: {sum(fixed.values())} baselined finding(s) are gone; "
              f"run `make lint-baseline-update` to shrink the baseline.")
    if new:
        print(f"{name}: {sum(new.values())} new finding(s):")
        for line in sorted(new.elements()):
            print(f"  {line}")
        return 1
    print(f"{name}: no new findings ({sum(current.values())} baselined)")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
