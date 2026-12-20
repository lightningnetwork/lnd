#!/usr/bin/env python3
"""Compact a P counterexample log of the bolt12sets model.

Keeps the steps that matter (World requests and replies, link messages,
monitor events, nondeterministic choices, the error) and writes enum values
by name, read from src/types.p.

Usage: compact_trace.py <BugFinding/..._0_0.txt>
"""

import re
import sys
from pathlib import Path

SRC = Path(__file__).resolve().parent.parent / "bolt12sets" / "src" / "types.p"

ENUM_RE = re.compile(r"enum\s+(\w+)\s*\{([^}]*)\}", re.S)


def enums():
    """Return {EnumName: [member, ...]}."""

    out = {}
    for name, body in ENUM_RE.findall(SRC.read_text()):
        body = re.sub(r"//[^\n]*", "", body)
        out[name] = [m.strip() for m in body.split(",") if m.strip()]

    return out


E = enums()

FIELDS = {
    "kind": "tKind", "st": "tState", "lk": "tLook", "err": "tErr",
    "res": "tRes", "reason": "tReason", "ref": "tRef",
}

KEEP = ("eWReq", "eHtlcAdd", "eHtlcReply", "eResolution", "eStartTimer",
        "eCrash", "eFlap", "eRestart", "eOpCancel", "eOpAddHold",
        "eOpReply", "eUnsubAll", "eWResp", "eTimerFire")


def name(enum, value):
    """Return the member name of an enum value."""

    return E[enum][int(value)]


def rewrite(line):
    """Replace enum integers by names."""

    line = re.sub(r"cb:<op:(\d)",
                  lambda m: "cb:<" + name("tCbOp", m.group(1)), line)
    line = re.sub(r"\bop:(\d)",
                  lambda m: name("tWOp", m.group(1)), line)
    for field, enum in FIELDS.items():
        line = re.sub(r"\b" + field + r":(\d)",
                      lambda m, f=field, e=enum: f + "=" + name(e, m.group(1)),
                      line)
    line = re.sub(r"<(\d+)->(\d)>",
                  lambda m: m.group(1) + ":" + name("tHState", m.group(2)),
                  line)
    line = re.sub(r"epoch:\d+, from:", "", line)
    line = re.sub(r", link:(Registry|EventLoop)\(\d+\), linkEpoch:0", "",
                  line)
    line = line.replace("with payload ", "")

    return line


def main():
    """Print the compact trace."""

    for raw in Path(sys.argv[1]).read_text().splitlines():
        keep = False
        if raw.startswith("<ErrorLog>") or raw.startswith("<RandomLog>"):
            keep = "Tick" not in raw
        elif raw.startswith("<MonitorLog>") and "processing event" in raw:
            keep = True
        elif raw.startswith("<SendLog>"):
            keep = any(f"event '{e} " in raw or f"event '{e}'" in raw
                       for e in KEEP)
        elif raw.startswith("<CreateLog>") or raw.startswith("<HaltLog>"):
            keep = True
        if not keep:
            continue
        line = rewrite(raw)
        line = re.sub(r"^<SendLog> '([^']*)' in state '[^']*' sent event ",
                      r"\1 -> ", line)
        line = re.sub(r"^<MonitorLog> (PImplementation\.)?(\w+) is "
                      r"processing event ", r"[\2] ", line)
        print(line[:300])


if __name__ == "__main__":
    main()
