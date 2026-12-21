#!/usr/bin/env python3
"""Run the mutants of mutants.py one at a time against the Go tests.

Each mutant replaces the nth occurrence of an exact text in one production
file. The runner writes the mutated file, runs the tests of that file's
package and of the packages in EXTRA that test it too, and writes the
original file back, also when the run is interrupted. A mutant is KILLED
when the tests fail, SURVIVED when they pass, NOT VIABLE when the package
does not build, and NOT FOUND when its text is not in the file (the code
moved on; edit mutants.py).

The tests skip the Postgres-backed tests and the store suites that need a
docker daemon, so the result does not depend on one.

Usage, from anywhere in the repository:

    formal/mutation/run.py                 # every mutant
    formal/mutation/run.py S01 R19 C01     # the named mutants

The output is one tab-separated line per mutant: id, result, the first
failing tests (at most three), description.
"""

import re
import subprocess
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
ROOT = HERE.parent.parent

SKIP = "TestMigrate|TestMigration|TestInvoices$|.*/[Pp]ostgres"
TIMEOUT = 1200

# EXTRA lists, per package directory, the other packages whose tests run the
# code of that package: the states of bolt12fsm run in the simulation world
# and in the invoice registry.
EXTRA = {
    "invoices/bolt12fsm": ["./invoices/bolt12fsm/fsmworld", "./invoices"],
}

sys.dont_write_bytecode = True
sys.path.insert(0, str(HERE))
from mutants import M  # noqa: E402


def mutate(text, old, new, nth):
    """Return text with the nth occurrence of old replaced, or None."""

    at = -1
    for _ in range(nth):
        at = text.find(old, at + 1)
        if at < 0:
            return None

    return text[:at] + new + text[at + len(old):]


def run(mutant):
    """Run one mutant and return (result, failing tests)."""

    _, path, old, new, nth, _ = mutant
    target = ROOT / path
    original = target.read_text()
    mutated = mutate(original, old, new, nth)
    if mutated is None:
        return "NOT FOUND", ""

    pkg = str(Path(path).parent)
    pkgs = ["./" + pkg] + EXTRA.get(pkg, [])

    target.write_text(mutated)
    try:
        proc = subprocess.run(
            ["go", "test", "-count=1", "-failfast", "-skip", SKIP] + pkgs,
            cwd=ROOT, capture_output=True, text=True, errors="replace",
            timeout=TIMEOUT,
        )
    except subprocess.TimeoutExpired:
        return "KILLED", "timeout"
    finally:
        target.write_text(original)

    out = proc.stdout + proc.stderr
    if proc.returncode == 0:
        return "SURVIVED", ""
    if "[build failed]" in out or "[setup failed]" in out:
        return "NOT VIABLE", ""

    failing = list(dict.fromkeys(re.findall(r"--- FAIL: (\S+)", out)))
    if not failing and "panic:" in out:
        failing = ["panic"]

    return "KILLED", ", ".join(failing[:3])


def main():
    """Run the selected mutants and print one line per mutant."""

    selected = set(sys.argv[1:])
    unknown = selected - {m[0] for m in M}
    if unknown:
        sys.exit(f"unknown mutants: {' '.join(sorted(unknown))}")

    for mutant in M:
        if selected and mutant[0] not in selected:
            continue
        result, failing = run(mutant)
        print("\t".join([mutant[0], result, failing, mutant[5]]),
              flush=True)


if __name__ == "__main__":
    main()
