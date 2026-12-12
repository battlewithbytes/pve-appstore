#!/usr/bin/env python3
"""Run the linters and compare their findings with committed baselines.

Usage:
    scripts/lint/lint.py check gofmt|staticcheck|ruff
    scripts/lint/lint.py update

Environment (set by the Makefile):
    STATICCHECK   path to the pinned staticcheck binary
    RUFF          ruff command (default "ruff")
    RUFF_VERSION  required ruff version, e.g. 0.17.7 (optional)

`check` runs one linter and fails (exit 1) on findings that are not in
scripts/lint/baselines/<name>.txt. Existing debt therefore does not block a
change, but new findings do. Findings that disappeared are reported so the
baseline can be shrunk with `update`.

`update` runs every linter first and rewrites the baselines only if all of
them ran cleanly, so a broken tool never replaces a good baseline.

Any sign that a linter did not actually run (an unexpected exit status,
anything on stderr, output that does not parse, a package that fails to load)
is an error (exit 2), never "no findings".

How findings are identified:
- staticcheck and ruff: file, check code, message and the text of the
  flagged source line, as a multiset. Line numbers are not used, so moving
  code does not create findings; a finding on a different line of source
  counts as new even in a file that already has debt. Limitation: the same
  check on an identical line of text in the same file is indistinguishable
  from the baselined one.
- gofmt: per file, the number of lines `gofmt -d` would change. A file that
  was formatted must stay formatted, and a file with formatting debt fails
  when its debt grows.
"""
import collections
import json
import os
import pathlib
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parents[2]
BASELINES = ROOT / "scripts" / "lint" / "baselines"
LINTERS = ("gofmt", "staticcheck", "ruff")


class ToolError(Exception):
    """The linter did not run cleanly; its result cannot be trusted."""


def run(cmd, ok_codes):
    try:
        p = subprocess.run(cmd, cwd=ROOT, capture_output=True, text=True)
    except OSError as e:
        raise ToolError(f"cannot run {cmd[0]}: {e}") from e
    if p.returncode not in ok_codes:
        raise ToolError(f"{' '.join(cmd[:3])} exited {p.returncode}:\n{p.stderr.strip() or p.stdout.strip()}")
    if p.stderr.strip():
        raise ToolError(f"{' '.join(cmd[:3])} wrote to stderr:\n{p.stderr.strip()}")
    return p


def clean(s):
    return " ".join(str(s).split())


def rel(path):
    p = pathlib.Path(path)
    try:
        return p.resolve().relative_to(ROOT).as_posix()
    except ValueError:
        return p.as_posix()


_lines_cache = {}


def source_line(path, line):
    if path not in _lines_cache:
        try:
            _lines_cache[path] = (ROOT / path).read_text(errors="replace").splitlines()
        except OSError:
            _lines_cache[path] = []
    lines = _lines_cache[path]
    return clean(lines[line - 1]) if 0 < line <= len(lines) else ""


def fingerprint(path, code, message, line):
    return "\t".join((path, clean(code), clean(message), source_line(path, line)))


def tracked(pattern):
    out = run(["git", "ls-files", "-z", "--", pattern], (0,)).stdout
    return [f for f in out.split("\0") if f]


# --- producers: each returns a Counter of finding keys ----------------------

def gofmt_findings():
    gofmt = os.environ.get("GOFMT", "gofmt")
    found = collections.Counter()
    for f in tracked("*.go"):
        # Newer gofmt exits 1 when -d prints a diff, older ones exit 0.
        p = run([gofmt, "-d", f], (0, 1))
        diff = p.stdout
        if p.returncode == 1 and not diff.strip():
            raise ToolError(f"gofmt -d {f} exited 1 without a diff")
        changed = sum(
            1 for ln in diff.splitlines()
            if ln[:1] in "+-" and not ln.startswith(("+++", "---"))
        )
        if changed:
            found[f] = changed
    return found


def staticcheck_findings():
    exe = os.environ.get("STATICCHECK")
    if not exe:
        raise ToolError("STATICCHECK is not set (run through make)")
    # Exit 1 means "findings reported"; it is also used for fatal errors, which
    # go to stderr (rejected by run) or leave no diagnostics (rejected below).
    p = run([exe, "-f", "json", "./..."], (0, 1))
    found = collections.Counter()
    for raw in p.stdout.splitlines():
        if not raw.strip():
            continue
        try:
            d = json.loads(raw)
            loc = d["location"]
            path, line, code, msg = rel(loc["file"]), int(loc["line"]), d["code"], d["message"]
        except (ValueError, KeyError, TypeError) as e:
            raise ToolError(f"unparsable staticcheck output: {raw!r} ({e})") from e
        if code == "compile":
            raise ToolError(f"package failed to load: {path}:{line}: {msg}")
        found[fingerprint(path, code, msg, line)] += 1
    if p.returncode == 1 and not found:
        raise ToolError("staticcheck exited 1 without reporting any finding")
    return found


def ruff_findings():
    ruff = os.environ.get("RUFF", "ruff").split()
    want = os.environ.get("RUFF_VERSION")
    if want:
        have = run(ruff + ["--version"], (0,)).stdout.split()[-1:]
        if have != [want]:
            raise ToolError(f"ruff {want} required, found {' '.join(have) or 'unknown'}")
    p = run(ruff + ["check", "--config", "sdk/python/ruff.toml", "--output-format", "json",
                    "--no-cache", "sdk/python"], (0, 1))
    try:
        items = json.loads(p.stdout or "[]")
    except ValueError as e:
        raise ToolError(f"unparsable ruff output: {e}") from e
    found = collections.Counter()
    for d in items:
        try:
            path, line, code, msg = rel(d["filename"]), int(d["location"]["row"]), d["code"], d["message"]
        except (KeyError, TypeError) as e:
            raise ToolError(f"unexpected ruff finding {d!r}") from e
        # A file ruff cannot parse is never debt: ruff 0.17 reports it as
        # "invalid-syntax", older versions with no rule code.
        if not code or code == "invalid-syntax" or code.startswith("E999"):
            raise ToolError(f"ruff could not parse {path}:{line}: {msg}")
        found[fingerprint(path, code, msg, line)] += 1
    if p.returncode == 1 and not found:
        raise ToolError("ruff exited 1 without reporting any finding")
    return found


PRODUCERS = {"gofmt": gofmt_findings, "staticcheck": staticcheck_findings, "ruff": ruff_findings}


# --- baselines ---------------------------------------------------------------

def baseline_path(name):
    return BASELINES / f"{name}.txt"


def load(name):
    found = collections.Counter()
    path = baseline_path(name)
    if not path.exists():
        return found
    for ln in path.read_text().splitlines():
        if not ln.strip():
            continue
        if name == "gofmt":
            f, _, n = ln.rpartition("\t")
            found[f] = int(n)
        else:
            found[ln] += 1
    return found


def render(name, found):
    if name == "gofmt":
        return "".join(f"{f}\t{n}\n" for f, n in sorted(found.items()))
    return "".join(ln + "\n" for ln in sorted(found.elements()))


def show(key):
    return key.replace("\t", "  |  ")


def check(name):
    current, base = PRODUCERS[name](), load(name)
    if name == "gofmt":
        new = [f"{f}: {n} line(s) need formatting (baseline {base[f]})" for f, n in sorted(current.items()) if n > base[f]]
        fixed = [f for f in sorted(base) if current[f] < base[f]]
        total = sum(1 for _ in base)
    else:
        new = [show(k) for k in sorted((current - base).elements())]
        fixed = [show(k) for k in sorted((base - current).elements())]
        total = sum(base.values())
    if fixed:
        print(f"{name}: {len(fixed)} baselined finding(s) fixed; run `make lint-baseline-update` to shrink the baseline:")
        for ln in fixed:
            print(f"  {ln}")
    if new:
        print(f"{name}: {len(new)} new finding(s):")
        for ln in new:
            print(f"  {ln}")
        return 1
    print(f"{name}: no new findings ({total} baselined)")
    return 0


def update():
    results = {}
    for name in LINTERS:  # run everything before writing anything
        results[name] = PRODUCERS[name]()
    BASELINES.mkdir(parents=True, exist_ok=True)
    for name, found in results.items():
        tmp = baseline_path(name).with_suffix(".tmp")
        tmp.write_text(render(name, found))
        os.replace(tmp, baseline_path(name))
        print(f"{name}: baseline now has {sum(found.values()) if name != 'gofmt' else len(found)} entr(ies)")
    return 0


def main(argv):
    try:
        if argv[1:2] == ["update"] and len(argv) == 2:
            return update()
        if len(argv) == 3 and argv[1] == "check" and argv[2] in PRODUCERS:
            return check(argv[2])
    except ToolError as e:
        print(f"lint error: {e}", file=sys.stderr)
        return 2
    print(__doc__, file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv))
