#!/usr/bin/env python3
"""Generate the version x scenario x group matrix of the bolt12sets P model.

Each cell fixes one configuration tuple, the monitors it asserts and the
expected result. The script writes bolt12sets/test/matrix_test.p (one driver
machine and one test case per cell), which is not checked in, and
bolt12sets/test/matrix.tsv, which check.sh reads to decide whether a cell
must be green or must produce a counterexample with the expected text.

Run it after changing a cell list; check.sh runs it with --check, which
regenerates matrix_test.p and fails when the checked-in manifest is stale.
"""

import argparse
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parent.parent

GREEN = "green"
BUG = "bug"


def p_value(value):
    """Render a Python value as a P literal."""

    if isinstance(value, bool):
        return "true" if value else "false"

    return str(value)


def p_tuple(fields):
    """Render a named tuple literal, one field per line."""

    parts = [f"{key} = {p_value(val)}" for key, val in fields.items()]

    return "(" + ",\n                ".join(parts) + ")"


# The field order must match tCfg in src/types.p.
BASE = {
    "version": "V5",
    "mutation": "M_None",
    "parts": 2,
    "sameLink": False,
    "foreignAmp": 0,
    "holdAdd": 0,
    "cancels": 0,
    "crashBudget": 0,
    "flapBudget": 0,
    "writeFailBudget": 0,
    "lostAckBudget": 0,
    "permanentWriteFail": False,
    "faultRowUpdate": False,
    "linkRetries": 3,
    "timers": True,
    "timerFaultBudget": 0,
}

# One fault or other writer per scenario, plus a combined one.
SCENARIOS = {
    "Baseline": {},
    "SameLink": {"sameLink": True},
    "Single": {"parts": 1},
    "Crash": {"crashBudget": 1},
    "Flap": {"flapBudget": 1},
    "TimerFault": {"timerFaultBudget": 1},
    "WriteFail": {"writeFailBudget": 1},
    "WriteLostAck": {"lostAckBudget": 1},
    "WritePermanent": {"permanentWriteFail": True},
    "RowLostAck": {"lostAckBudget": 1, "faultRowUpdate": True},
    "Cancel": {"cancels": 2},
    "CancelLostAck": {"cancels": 2, "lostAckBudget": 1},
    "ForeignAmp": {"foreignAmp": 1},
    "ForeignAmpSingle": {"foreignAmp": 1, "parts": 1},
    "HoldAdd": {"holdAdd": 1},
    "HoldAddSingle": {"holdAdd": 1, "parts": 1},
    "HoldAddCancel": {"holdAdd": 1, "cancels": 2},
    "Combined": {"foreignAmp": 1, "crashBudget": 1, "lostAckBudget": 1,
                 "cancels": 1},
}

VERSIONS = ["V0", "V1", "V2", "V3", "V4", "V5"]

HOT = "EveryHeldHtlcResolves detected liveness bug"

GROUPS = {
    "LinkErr": (["LinkErrOnlyOnFault"], "LINKERR:"),
    "Preimage": (["PreimageDurable"], "PREIMAGE:"),
    "Double": (["NoDoubleOutcome"], "DOUBLE:"),
    "Liveness": (["EveryHeldHtlcResolves"], HOT),
    "Payable": (["PayableUnlessCanceled"], "UNPAYABLE:"),
    "SetKept": (["SetEndsOnlyByOwnRow"], "SETEND:"),
}

# BUGS lists the (version, scenario, group) cells that must find a bug. Every
# other cell must be green under both schedulers. README.md explains each.
BUGS = set()
for _v in VERSIONS:
    BUGS |= {
        (_v, "WritePermanent", "Liveness"),
        (_v, "HoldAdd", "Payable"),
        (_v, "HoldAddCancel", "Payable"),
    }
# From V4 on the spontaneous AMP invoice no longer holds the hash.
for _v in ["V0", "V1", "V2", "V3"]:
    BUGS |= {
        (_v, "ForeignAmp", "Payable"),
        (_v, "Combined", "Payable"),
    }
for _v in ["V0", "V1", "V2"]:
    BUGS |= {
        (_v, "CancelLostAck", "Liveness"),
        (_v, "Combined", "Liveness"),
    }
for _v in ["V1", "V2", "V3"]:
    BUGS |= {
        (_v, "ForeignAmpSingle", "Payable"),
    }
for _v in ["V1", "V2", "V3", "V4", "V5"]:
    BUGS |= {
        (_v, "HoldAddSingle", "Payable"),
    }
# Before V5 a replay of a held HTLC loses a timer fail that comes between
# its lookup and its subscription, and a timer that hits a store error is
# dropped.
for _v in ["V0", "V1", "V2", "V3", "V4"]:
    BUGS |= {
        (_v, "Flap", "Liveness"),
        (_v, "TimerFault", "Liveness"),
    }
BUGS |= {
    ("V0", "ForeignAmpSingle", "LinkErr"),
    ("V0", "HoldAddSingle", "LinkErr"),
    ("V0", "ForeignAmp", "Liveness"),
    ("V0", "ForeignAmpSingle", "Liveness"),
    ("V0", "HoldAdd", "Liveness"),
    ("V0", "HoldAddSingle", "Liveness"),
    ("V0", "HoldAddCancel", "Liveness"),
}
for _v in ["V0", "V1", "V2"]:
    BUGS |= {
        (_v, "HoldAdd", "SetKept"),
        (_v, "HoldAddCancel", "SetKept"),
    }
for _v in ["V0", "V1"]:
    BUGS |= {
        (_v, "ForeignAmp", "SetKept"),
        (_v, "Combined", "SetKept"),
    }

# MUTATIONS: (name, version, scenario, mutation, monitors, expected text).
# Each makes one monitor fire: the P analog of a canary.
# LookupErrToLink runs on HoldAdd: from V4 on, the hold invoice is the only
# modelled row of another invoice under the hash. The cells run on V5, the
# current code.
MUTATIONS = [
    ("LookupErrToLink", "V5", "HoldAdd", "M_LookupErrToLink",
     ["LinkErrOnlyOnFault"], "LINKERR:"),
    ("SettleOnWriteError", "V5", "WriteFail", "M_SettleOnWriteError",
     ["PreimageDurable"], "PREIMAGE:"),
    ("TimerFailsSettled", "V5", "Baseline", "M_TimerFailsSettled",
     ["NoDoubleOutcome"], "DOUBLE:"),
    ("TimerNoNotify", "V5", "Baseline", "M_TimerNoNotify",
     ["EveryHeldHtlcResolves"], HOT),
    ("NoCancelNotify", "V5", "CancelLostAck", "M_NoCancelNotify",
     ["EveryHeldHtlcResolves"], HOT),
    ("AddIgnoresSet", "V5", "HoldAdd", "M_AddIgnoresSet",
     ["SetEndsOnlyByOwnRow"], "SETEND:"),
    ("TimerNoRetry", "V5", "TimerFault", "M_TimerNoRetry",
     ["EveryHeldHtlcResolves"], HOT),
    ("NoMissedResolution", "V5", "Flap", "M_NoMissedResolution",
     ["EveryHeldHtlcResolves"], HOT),
]


def cells():
    """Return the matrix."""

    out = []
    for version in VERSIONS:
        for scenario, overrides in SCENARIOS.items():
            cfg = dict(BASE, version=version, **overrides)
            for group, (specs, text) in GROUPS.items():
                bug = (version, scenario, group) in BUGS
                out.append({
                    "name": f"{version}{scenario}{group}",
                    "cfg": cfg,
                    "specs": specs,
                    "expect": BUG if bug else GREEN,
                    "text": text if bug else "",
                })

    for name, version, scenario, mutation, specs, text in MUTATIONS:
        cfg = dict(BASE, version=version, mutation=mutation,
                   **SCENARIOS[scenario])
        out.append({
            "name": f"Mutation{name}",
            "cfg": cfg,
            "specs": specs,
            "expect": BUG,
            "text": text,
        })

    return out


MODULE = "B12Module"
MACHINES = [
    "Harness", "World", "Registry", "EventLoop", "Link", "Operator", "Env",
]


def render():
    """Render the P test file and the manifest."""

    lines = [
        "// matrix_test.p - Generated by scripts/gen_matrix.py.",
        "// Do not edit by hand; edit the cell list and regenerate.",
        "",
        f"module {MODULE} = {{ " + ", ".join(MACHINES) + " };",
        "",
    ]
    manifest = []
    for cell in cells():
        machine = f"Cell{cell['name']}"
        lines += [
            f"machine {machine} {{",
            "    start state Init {",
            "        entry {",
            "            new Harness(" + p_tuple(cell["cfg"]) + ");",
            "        }",
            "    }",
            "}",
            "",
            f"test tc{cell['name']} [main={machine}]:",
            "  assert " + ", ".join(cell["specs"]) +
            f" in (union {MODULE}, {{ {machine} }});",
            "",
        ]
        manifest.append(
            "\t".join([f"tc{cell['name']}", cell["expect"], cell["text"]])
        )

    return "\n".join(lines), "\n".join(manifest) + "\n"


def main():
    """Write or check the generated matrix files."""

    parser = argparse.ArgumentParser()
    parser.add_argument(
        "--check", action="store_true",
        help="fail if the checked-in manifest differs from the generated one",
    )
    args = parser.parse_args()

    test_p, manifest = render()
    test_dir = ROOT / "bolt12sets" / "test"

    # matrix_test.p is a build input only: it is written on every run and
    # is not checked in. The manifest is checked in, so that a change to
    # the cell list shows in review.
    (test_dir / "matrix_test.p").write_text(test_p)

    path = test_dir / "matrix.tsv"
    if args.check:
        if not path.exists() or path.read_text() != manifest:
            print(f"stale generated file: {path}", file=sys.stderr)
            sys.exit(1)
        return

    path.write_text(manifest)

if __name__ == "__main__":
    main()
